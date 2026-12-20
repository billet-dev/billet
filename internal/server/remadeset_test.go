package server

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
)

// These are #2377: a tier's scale set deleted and made again under a new id while the control plane
// runs.

// remadeSets opens a session only on the set GitHub holds now, and describes the tier's set by name
// as found (nil is none by that name).
type remadeSets struct {
	fakeProvisioner

	mu       sync.Mutex
	now      int
	found    *ScaleSet
	findErr  error
	opened   []int
	describe int
}

func (r *remadeSets) Session(_ context.Context, id int, _ string) (Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.opened = append(r.opened, id)
	if id != r.now {
		return nil, errors.New("scale set not reachable")
	}

	return &fakeSession{}, nil
}

func (r *remadeSets) DescribeScaleSet(_ context.Context, _, _ string) (*ScaleSet, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.describe++

	return r.found, r.findErr
}

// A SET MADE AGAIN IS SERVED UNDER ITS NEW ID, PROVED BY GITHUB NAMING IT (#2377): the open on the old id
// fails, the tier's set is looked up by its name, found under another id, recorded as the tier's, and
// opened on; the set the listener reads is moved with it.
func TestASessionOnARemadeScaleSetOpensOnItsNewID(t *testing.T) {
	t.Parallel()

	db := openState(t)
	tier := &config.Tier{Label: "linux", RunnerGroup: "billet"}
	prov := &remadeSets{now: 202, found: &ScaleSet{ID: 202, Name: tier.ScaleSetName(), Group: "billet"}}
	s := &Server{log: slog.New(slog.DiscardHandler), owner: "billet", completionStore: db,
		targets: []Target{{Config: config.GitHubTarget{Name: "default", Org: "acme", InstallationID: 7}, Provisioner: prov}}}

	set := &ScaleSet{ID: 101, Name: tier.ScaleSetName(), Group: "billet"}

	if _, err := s.openSession(t.Context(), tier, set, prov); err != nil {
		t.Fatalf("openSession on a set made again: %v", err)
	}

	if set.ID != 202 {
		t.Fatalf("the tier's set is %d after the open; want the new 202", set.ID)
	}

	if prov.opened[len(prov.opened)-1] != 202 {
		t.Fatalf("opened %v; want the last open on 202", prov.opened)
	}

	recorded, err := db.ScaleSets(t.Context(), "acme")
	if err != nil || len(recorded) != 1 || recorded[0].ID != 202 {
		t.Fatalf("the recorded sets are %+v, %v; want the tier's set recorded under 202", recorded, err)
	}
}

// AND NOTHING SHORT OF THAT PROOF MOVES IT: nothing by the tier's name, the same id, or a lookup that
// failed leave the set as it was and the open's failure as it was, asked once.
func TestASessionThatFailsWithNoProofOfANewSetMovesNothing(t *testing.T) {
	t.Parallel()

	for name, prov := range map[string]*remadeSets{
		"nothing by its name": {now: 0},
		"the same id":         {now: 0, found: &ScaleSet{ID: 101}},
		"a lookup failed":     {now: 0, findErr: errors.New("github unavailable")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := &Server{log: slog.New(slog.DiscardHandler), owner: "billet"}
			set := &ScaleSet{ID: 101}

			if _, err := s.openSession(t.Context(), &config.Tier{Label: "linux"}, set, prov); err == nil {
				t.Fatal("an open that failed with no proof of a new set was reported as success")
			}

			if set.ID != 101 || len(prov.opened) != 1 || prov.describe != 1 {
				t.Fatalf("set %d after opening %v and %d lookups; want 101, one open and one lookup", set.ID,
					prov.opened, prov.describe)
			}
		})
	}
}

// A LISTENER FOLLOWS ITS SET TO THE ONE ITS SESSION WAS OPENED ON (#2377), and forgets the old set's kept
// assignments: GitHub sends no cancellation for a deleted set's assignments and gives their jobs to the
// new one, so none of them may buy anything.
func TestAListenerFollowsItsRemadeScaleSetAndForgetsTheOldOnesKeptAssignments(t *testing.T) {
	t.Parallel()

	db := openState(t)
	tiers := []config.Tier{tierOf("linux", 2)}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, tiers)
	if err != nil {
		t.Fatal(err)
	}

	set := 101
	l := NewListener(a, "linux", nil, WithCompletionStore(db), WithGitHubTarget("acme"), WithScaleSetID(set),
		WithScaleSetSource(func() int { return set }),
		WithSessionReopen(func(context.Context) (Session, error) {
			set = 202

			return &fakeSession{}, nil
		}))

	if _, err := a.KeepAssignments(t.Context(), l.keptSet(), []alloc.KeptAssignment{
		{JobID: "J-old", RunID: 1, RequestID: -1, ReceivedAt: time.Now()},
	}); err != nil {
		t.Fatalf("keep an assignment of the old set: %v", err)
	}

	l.loadKept(t.Context())

	if err := l.openFirstSession(t.Context()); err != nil {
		t.Fatalf("openFirstSession: %v", err)
	}

	if l.scaleSetID != 202 {
		t.Fatalf("the listener serves set %d; want the one its session was opened on, 202", l.scaleSetID)
	}

	if l.kept.loaded || len(l.kept.rows) != 0 {
		t.Fatalf("the listener still holds the old set's kept rows %+v", l.kept.rows)
	}

	old, err := a.KeptAssignments(t.Context(), alloc.KeptSet{Target: "acme", ScaleSetID: 101})
	if err != nil || len(old) != 0 {
		t.Fatalf("the old set keeps %+v, %v; want its assignments forgotten", old, err)
	}
}

// AND THROUGH A RECOVERY (#2377): a session that fails while the tier serves is reopened on the set made
// again, and the listener follows it there, forgetting the old set's kept assignments. Not parallel:
// fastSessionReopen sets the package's backoff.
func TestAListenerFollowsItsRemadeScaleSetThroughARecovery(t *testing.T) {
	fastSessionReopen(t)

	db := openState(t)
	tiers := []config.Tier{tierOf("linux", 2)}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, tiers)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.KeepAssignments(t.Context(), alloc.KeptSet{Target: "acme", ScaleSetID: 101}, []alloc.KeptAssignment{
		{JobID: "J-old", RunID: 1, RequestID: -1, ReceivedAt: time.Now()},
	}); err != nil {
		t.Fatalf("keep an assignment of the old set: %v", err)
	}

	var mu sync.Mutex

	set := 101
	failing := &fakeSession{onGet: func() (*Message, error) { return nil, errBrokerTimedOut }}
	l := NewListener(a, "linux", failing, WithCompletionStore(db), WithGitHubTarget("acme"),
		WithLogger(slog.New(slog.DiscardHandler)), WithScaleSetID(set),
		WithScaleSetSource(func() int {
			mu.Lock()
			defer mu.Unlock()

			return set
		}),
		WithSessionReopen(func(context.Context) (Session, error) {
			mu.Lock()
			set = 202
			mu.Unlock()

			return &fakeSession{longPoll: 10 * time.Millisecond}, nil
		}))

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- l.Run(ctx) }()

	t.Cleanup(func() {
		stop()
		<-done
	})

	within, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	waitUntil(within, t, "the old set's kept assignment to be forgotten after the recovery", func() bool {
		old, err := a.KeptAssignments(t.Context(), alloc.KeptSet{Target: "acme", ScaleSetID: 101})

		return err == nil && len(old) == 0
	})
}
