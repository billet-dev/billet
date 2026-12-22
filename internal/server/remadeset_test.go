package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// These are #2377: a tier's scale set deleted and made again under a new id while the control plane
// runs.

// errSetGone is what opening a session on a set GitHub no longer holds answers here.
var errSetGone = errors.New("scale set not reachable")

// remadeSets opens a session only on the set GitHub holds now, and describes the tier's set by name
// as found on its first lookup only (nil is none by that name), so a caller that looks again and
// again fails on what it was asked rather than spinning.
type remadeSets struct {
	fakeProvisioner

	mu       sync.Mutex
	now      int
	found    *ScaleSet
	findErr  error
	opened   []int
	describe int
	asked    [][2]string
	// labels is what the set found carries, nil being the labels asked; askedLabels what it was asked.
	labels      []string
	askedLabels [][]string
}

func (r *remadeSets) Session(_ context.Context, id int, _ string) (Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.opened = append(r.opened, id)
	if id != r.now {
		return nil, errSetGone
	}

	return &fakeSession{}, nil
}

func (r *remadeSets) FindScaleSet(_ context.Context, name, group string, labels []string) (*ScaleSet, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.describe++
	r.asked = append(r.asked, [2]string{name, group})
	r.askedLabels = append(r.askedLabels, slices.Clone(labels))

	switch {
	case r.describe > 1 || r.found == nil && r.findErr == nil:
		return nil, ErrNoScaleSet
	case r.found != nil && r.labels != nil && !slices.Equal(r.labels, labels):
		// HELD TO THE LABELS ASKED, as the client holds a set it finds.
		return nil, errors.New("scale set has labels billet never asked for")
	}

	return r.found, r.findErr
}

// remadeServer is a control plane serving one target, recording into db.
func remadeServer(db *state.DB, prov Provisioner, targets int) *Server {
	s := &Server{log: slog.New(slog.DiscardHandler), owner: "billet", completionStore: db}
	for i := range targets {
		s.targets = append(s.targets, Target{Config: config.GitHubTarget{Name: []string{"default", "second"}[i],
			Org: []string{"acme", "widgets"}[i], InstallationID: int64(7 + i)}, Provisioner: prov})
	}

	return s
}

// remadeTier is a tier whose runs_on is not its label, so a lookup by the wrong one shows.
func remadeTier() *config.Tier {
	return &config.Tier{Label: "linux", RunsOn: "billet-linux", RunnerGroup: "billet"}
}

// A SET MADE AGAIN IS SERVED UNDER ITS NEW ID, PROVED BY GITHUB NAMING IT (#2377): the open on the old id
// fails, the tier's set is looked up once by its own name and runner group, found under another id and
// group, recorded as the tier's, and opened on; the tier's set is moved with it.
func TestASessionOnARemadeScaleSetOpensOnItsNewID(t *testing.T) {
	t.Parallel()

	db := openState(t)
	tier := remadeTier()
	prov := &remadeSets{now: 202, found: &ScaleSet{ID: 202, Name: tier.ScaleSetName(), Group: "billet"}}
	s := remadeServer(db, prov, 1)

	set := &ScaleSet{ID: 101, Name: tier.ScaleSetName(), Group: "billet"}

	if err := db.RecordScaleSet(t.Context(), state.ScaleSetRecord{Target: "acme", RunnerGroup: "billet",
		Label: tier.ScaleSetName(), ID: 101}); err != nil {
		t.Fatalf("record the set the tier started on: %v", err)
	}

	if _, err := s.openSession(t.Context(), tier, set, prov); err != nil {
		t.Fatalf("openSession on a set made again: %v", err)
	}

	if set.ID != 202 {
		t.Fatalf("the tier's set is %+v after the open; want 202", set)
	}

	if !slices.Equal(prov.opened, []int{101, 202}) || prov.describe != 1 ||
		prov.asked[0] != [2]string{tier.ScaleSetName(), "billet"} ||
		!slices.Equal(prov.askedLabels[0], []string{tier.ScaleSetName()}) {
		t.Fatalf("opened %v after %d lookups asking %v; want 101 then 202, one lookup of %s in billet", prov.opened,
			prov.describe, prov.asked, tier.ScaleSetName())
	}

	recorded, err := db.ScaleSets(t.Context(), "acme")
	if err != nil || len(recorded) != 1 || recorded[0].ID != 202 || recorded[0].RunnerGroup != "billet" ||
		recorded[0].Label != tier.ScaleSetName() {
		t.Fatalf("the recorded sets are %+v, %v; want the row of the set it started on replaced by 202", recorded, err)
	}
}

// AND NOTHING SHORT OF THAT PROOF MOVES IT: nothing by the tier's name, the same id, an id of 0, a lookup
// that failed whatever it answered, a record that failed, or a target the tier does not resolve to leave
// the set as it was and the open's failure as it was, after one lookup.
func TestASessionThatFailsWithNoProofOfANewSetMovesNothing(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		prov    *remadeSets
		closed  bool
		targets int
	}{
		"nothing by its name": {prov: &remadeSets{now: 202}},
		"the same id":         {prov: &remadeSets{now: 202, found: &ScaleSet{ID: 101}}},
		"an id of 0":          {prov: &remadeSets{now: 202, found: &ScaleSet{ID: 0}}},
		"a lookup failed":     {prov: &remadeSets{now: 202, found: &ScaleSet{ID: 202}, findErr: errors.New("github unavailable")}},
		"another set of its name, with other labels": {prov: &remadeSets{now: 202, found: &ScaleSet{ID: 202},
			labels: []string{"linux", "gpu"}}, targets: 1},
		"a record failed":                    {prov: &remadeSets{now: 202, found: &ScaleSet{ID: 202}}, closed: true, targets: 1},
		"a target the tier resolves to none": {prov: &remadeSets{now: 202, found: &ScaleSet{ID: 202}}, targets: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			db := openState(t)
			if tc.closed {
				if err := db.Close(); err != nil {
					t.Fatalf("close the ledger: %v", err)
				}
			}

			s := remadeServer(db, tc.prov, tc.targets)
			set := &ScaleSet{ID: 101}

			if _, err := s.openSession(t.Context(), &config.Tier{Label: "linux"}, set, tc.prov); !errors.Is(err, errSetGone) {
				t.Fatalf("openSession = %v; want the open's own failure", err)
			}

			if set.ID != 101 || len(tc.prov.opened) != 1 || tc.prov.describe != 1 {
				t.Fatalf("set %d after opening %v and %d lookups; want 101, one open and one lookup", set.ID,
					tc.prov.opened, tc.prov.describe)
			}
		})
	}
}

// keepOld keeps one assignment of set 101 under acme, and holds that it was kept.
func keepOld(t *testing.T, a *alloc.Allocator) {
	t.Helper()

	kept, err := a.KeepAssignments(t.Context(), alloc.KeptSet{Target: "acme", ScaleSetID: 101}, []alloc.KeptAssignment{
		{JobID: "J-old", RunID: 1, RequestID: -1, ReceivedAt: time.Now()},
	})
	if err != nil || !slices.Equal(kept, []string{"J-old"}) {
		t.Fatalf("keep an assignment of the old set: %v, %v; want J-old kept", kept, err)
	}
}

// oldForgotten reports whether set 101's kept assignments are gone.
func oldForgotten(t *testing.T, a *alloc.Allocator) bool {
	t.Helper()

	old, err := a.KeptAssignments(t.Context(), alloc.KeptSet{Target: "acme", ScaleSetID: 101})

	return err == nil && len(old) == 0
}

// remadeAllocator is a ledger and an allocator of one tier.
func remadeAllocator(t *testing.T) (*state.DB, *alloc.Allocator) {
	t.Helper()

	db := openState(t)

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tierOf("linux", 2)})
	if err != nil {
		t.Fatal(err)
	}

	return db, a
}

// A LISTENER FOLLOWS ITS SET TO THE ONE ITS SESSION WAS OPENED ON (#2377), and forgets the old set's kept
// assignments: GitHub sends no cancellation for a deleted set's assignments and gives their jobs to the
// new one, so none of them may buy anything.
func TestAListenerFollowsItsRemadeScaleSetAndForgetsTheOldOnesKeptAssignments(t *testing.T) {
	t.Parallel()

	db, a := remadeAllocator(t)

	set := 101
	l := NewListener(a, "linux", nil, WithCompletionStore(db), WithGitHubTarget("acme"), WithScaleSetID(set),
		WithScaleSetSource(func() int { return set }),
		WithSessionReopen(func(context.Context) (Session, error) {
			set = 202

			return &fakeSession{}, nil
		}))

	keepOld(t, a)

	if kept, err := a.KeepAssignments(t.Context(), alloc.KeptSet{Target: "acme", ScaleSetID: 202}, []alloc.KeptAssignment{
		{JobID: "J-new", RunID: 2, RequestID: -2, ReceivedAt: time.Now()},
	}); err != nil || !slices.Equal(kept, []string{"J-new"}) {
		t.Fatalf("keep an assignment of the new set: %v, %v; want J-new kept", kept, err)
	}

	l.loadKept(t.Context())

	if !l.kept.loaded || len(l.kept.rows) != 1 {
		t.Fatalf("the listener holds %+v of the old set's kept rows (loaded %t); want its one", l.kept.rows, l.kept.loaded)
	}

	if err := l.openFirstSession(t.Context()); err != nil {
		t.Fatalf("openFirstSession: %v", err)
	}

	if l.scaleSetID != 202 {
		t.Fatalf("the listener serves set %d; want the one its session was opened on, 202", l.scaleSetID)
	}

	if l.kept.loaded || len(l.kept.rows) != 0 {
		t.Fatalf("the listener still holds the old set's kept rows %+v", l.kept.rows)
	}

	if !oldForgotten(t, a) {
		t.Fatal("the old set's kept assignments are still kept")
	}

	// AND ONLY THE OLD SET'S: an assignment the new set gave since is kept.
	newer, err := a.KeptAssignments(t.Context(), alloc.KeptSet{Target: "acme", ScaleSetID: 202})
	if err != nil || len(newer) != 1 || newer[0].JobID != "J-new" {
		t.Fatalf("the new set keeps %+v, %v; want its J-new still kept", newer, err)
	}
}

// AND AS THE CONTROL PLANE WIRES IT (#2377): a listener given a tier's session options, opening through
// openSession on a set made again, serves the set that open moved to.
func TestATiersListenerFollowsTheSetItsOpenMovedTo(t *testing.T) {
	t.Parallel()

	db, a := remadeAllocator(t)
	tier := remadeTier()
	prov := &remadeSets{now: 202, found: &ScaleSet{ID: 202, Name: tier.ScaleSetName(), Group: "billet"}}
	s := remadeServer(db, prov, 1)
	set := &ScaleSet{ID: 101, Name: tier.ScaleSetName(), Group: "billet"}
	session := s.sessionOpts(tier, set, prov)

	l := NewListener(a, "linux", nil, WithCompletionStore(db), WithGitHubTarget("acme"), WithScaleSetID(set.ID),
		session[0], session[1])

	keepOld(t, a)

	if err := l.openFirstSession(t.Context()); err != nil {
		t.Fatalf("openFirstSession: %v", err)
	}

	if l.scaleSetID != 202 || !oldForgotten(t, a) {
		t.Fatalf("the listener serves set %d (old set forgotten: %t); want 202 and the old one's rows forgotten",
			l.scaleSetID, oldForgotten(t, a))
	}
}

// AND THROUGH A RECOVERY (#2377): a session that fails while the tier serves is reopened on the set made
// again, and the listener follows it there, forgetting the old set's kept assignments. Not parallel:
// fastSessionReopen sets the package's backoff.
func TestAListenerFollowsItsRemadeScaleSetThroughARecovery(t *testing.T) {
	fastSessionReopen(t)

	db, a := remadeAllocator(t)
	keepOld(t, a)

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
		return oldForgotten(t, a)
	})
}

// AND ITS OLD SET'S IDLE RUNNER SERVES IT NO MORE (#2377 review, with #2376's count by set): a runner the
// node plane recorded to the set the tier left takes none of the new set's work, so once the listener has
// followed its set the tier buys for the new set's waiting job and retires the old set's idle runner.
func TestAFollowedSetsWorkIsBoughtForBesideTheOldSetsIdleRunner(t *testing.T) {
	t.Parallel()

	db, a := remadeAllocator(t)
	registerHost(t, a)

	set := 101
	l := NewListener(a, "linux", nil, WithCompletionStore(db), WithGitHubTarget("acme"), WithScaleSetID(set),
		WithRunner(&launchLog{}), WithScaleSetSource(func() int { return set }),
		WithSessionReopen(func(context.Context) (Session, error) {
			set = 202

			return &fakeSession{}, nil
		}))

	if err := l.reconcilePool(t.Context(), 1); err != nil {
		t.Fatalf("reconcile on set 101: %v", err)
	}

	old, err := a.PoolRunners(t.Context(), "linux")
	if err != nil || len(old) != 1 {
		t.Fatalf("the pool is %+v, %v; want its one runner of set 101", old, err)
	}

	lease, err := a.Lease(t.Context(), old[0].LeaseID)
	if err != nil {
		t.Fatalf("read the runner's lease: %v", err)
	}

	if err := a.RecordLeaseScaleSet(t.Context(), lease.ID, lease.Epoch, 101); err != nil {
		t.Fatalf("record the set the runner was minted on: %v", err)
	}

	if err := l.openFirstSession(t.Context()); err != nil || l.scaleSetID != 202 {
		t.Fatalf("openFirstSession: %v, serving %d; want the set made again, 202", err, l.scaleSetID)
	}

	if err := l.reconcilePool(t.Context(), 1); err != nil {
		t.Fatalf("reconcile on set 202: %v", err)
	}

	now, err := a.PoolRunners(t.Context(), "linux")
	if err != nil {
		t.Fatalf("PoolRunners: %v", err)
	}

	var bought, oldIdle int

	for _, r := range now {
		switch {
		case r.LeaseID != old[0].LeaseID:
			bought++
		case r.Status == alloc.PoolRunnerIdle:
			oldIdle++
		}
	}

	if bought != 1 || oldIdle != 0 {
		t.Fatalf("the pool is %+v; want one runner bought for set 202 and the old set's idle runner retired", now)
	}
}

// remadeRun is a listener running on its own clock, its session one that answers empty polls as a
// session on a deleted set does (D1), asked whether its set was made again by a check answering as
// told, and the counts a test reads.
type remadeRun struct {
	mu                   sync.Mutex
	now                  time.Time
	set, asked, reopened int
	answer, oldClosed    bool
	old, fresh           *fakeSession
	a                    *alloc.Allocator
	polling              chan struct{}
}

func runRemade(t *testing.T, answer bool) *remadeRun {
	t.Helper()

	db, a := remadeAllocator(t)
	keepOld(t, a)

	r := &remadeRun{now: time.Date(2026, 12, 20, 22, 0, 0, 0, time.UTC), set: 101, answer: answer, a: a,
		polling: make(chan struct{}), fresh: &fakeSession{longPoll: 10 * time.Millisecond}}

	var once sync.Once

	r.old = &fakeSession{longPoll: 10 * time.Millisecond, onPoll: func(int) { once.Do(func() { close(r.polling) }) },
		onClose: func(context.Context) error {
			r.mu.Lock()
			defer r.mu.Unlock()

			r.oldClosed = true

			return nil
		}}

	l := NewListener(a, "linux", r.old, WithCompletionStore(db), WithGitHubTarget("acme"),
		WithLogger(slog.New(slog.DiscardHandler)), WithScaleSetID(101),
		WithClock(func() time.Time {
			r.mu.Lock()
			defer r.mu.Unlock()

			return r.now
		}),
		WithScaleSetSource(func() int {
			r.mu.Lock()
			defer r.mu.Unlock()

			return r.set
		}),
		WithRemadeCheck(func(context.Context) bool {
			r.mu.Lock()
			defer r.mu.Unlock()

			r.asked++
			if r.answer {
				r.set = 202
			}

			return r.answer
		}),
		WithSessionReopen(func(context.Context) (Session, error) {
			r.mu.Lock()
			defer r.mu.Unlock()

			r.reopened++

			return r.fresh, nil
		}))

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- l.Run(ctx) }()

	t.Cleanup(func() {
		stop()
		<-done
	})

	return r
}

// polls is how many polls a session has answered.
func polls(f *fakeSession) int {
	f.acquiredMu.Lock()
	defer f.acquiredMu.Unlock()

	return f.polled
}

// advance moves the listener's clock on.
func (r *remadeRun) advance(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.now = r.now.Add(d)
}

// A SET MADE AGAIN IS FOLLOWED THOUGH ITS SESSION STILL ANSWERS (#2377): a session open on a deleted
// set goes on answering empty polls (D1, 2026-12-20), so the listener asks every remadeCheckEvery on its
// own clock, never before, and a proof of a new set replaces the session as a failed poll does: the old
// session closed, one opened, polled from then on, and the set followed, its old kept assignments
// forgotten.
func TestAListenerAsksWhetherItsSetWasRemadeWhileItsSessionStillAnswers(t *testing.T) {
	t.Parallel()

	r := runRemade(t, true)

	within, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	select {
	case <-r.polling:
	case <-within.Done():
		t.Fatal("the listener never polled")
	}

	// NOT ASKED BEFORE ITS PERIOD, however often it polls, even a second short of it.
	r.advance(remadeCheckEvery - time.Second)

	waitUntil(within, t, "several polls", func() bool { return polls(r.old) >= 5 })

	r.mu.Lock()
	early := r.asked
	r.mu.Unlock()

	if early != 0 {
		t.Fatalf("the set was asked about %d times before its period", early)
	}

	r.advance(2 * time.Second)

	waitUntil(within, t, "the new session to be polled", func() bool { return polls(r.fresh) >= 2 })

	r.mu.Lock()
	asked, reopened, closed := r.asked, r.reopened, r.oldClosed
	r.mu.Unlock()

	if asked != 1 || reopened != 1 || !closed {
		t.Fatalf("asked %d times, reopened %d, the old session closed %t; want one ask, one reopen, the old closed",
			asked, reopened, closed)
	}

	if !oldForgotten(t, r.a) {
		t.Fatal("the old set's kept assignments are still kept after the set was followed")
	}

	// THE DEAD SESSION IS POLLED NO MORE.
	before := polls(r.old)

	waitUntil(within, t, "more polls of the new session", func() bool { return polls(r.fresh) >= 6 })

	if after := polls(r.old); after != before {
		t.Fatalf("the old session was polled %d more times after it was replaced", after-before)
	}
}

// AND A CHECK THAT PROVES NOTHING CHANGES NOTHING (#2377): asked once a period, it leaves the session it
// has, still polled, and the set and its kept assignments as they were.
func TestAListenerWhoseSetWasNotRemadeKeepsItsSession(t *testing.T) {
	t.Parallel()

	r := runRemade(t, false)

	within, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	select {
	case <-r.polling:
	case <-within.Done():
		t.Fatal("the listener never polled")
	}

	for period := 1; period <= 2; period++ {
		r.advance(remadeCheckEvery + time.Second)

		waitUntil(within, t, "the set to be asked about once more", func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()

			return r.asked == period
		})
	}

	before := polls(r.old)
	waitUntil(within, t, "the old session to go on being polled", func() bool { return polls(r.old) >= before+3 })

	r.mu.Lock()
	asked, reopened, closed := r.asked, r.reopened, r.oldClosed
	r.mu.Unlock()

	if asked != 2 || reopened != 0 || closed {
		t.Fatalf("asked %d times, reopened %d, the old session closed %t; want two asks and nothing replaced",
			asked, reopened, closed)
	}

	if oldForgotten(t, r.a) {
		t.Fatal("a check that proved nothing forgot the set's kept assignments")
	}
}

// AND THE CHECK A TIER'S LISTENER IS GIVEN IS THE SERVER'S PROOF (#2377): it moves the tier's set only
// once GitHub names one of the tier's name under another id, as a failed open's lookup does.
func TestATiersRemadeCheckIsTheServersProof(t *testing.T) {
	t.Parallel()

	db, a := remadeAllocator(t)
	tier := remadeTier()
	prov := &remadeSets{now: 202, found: &ScaleSet{ID: 202, Name: tier.ScaleSetName(), Group: "billet"}}
	s := remadeServer(db, prov, 1)
	set := &ScaleSet{ID: 101, Name: tier.ScaleSetName(), Group: "billet"}
	session := s.sessionOpts(tier, set, prov)

	l := NewListener(a, "linux", nil, session[0], session[1], session[2])
	if l.remadeCheck == nil {
		t.Fatal("the tier's listener was given no check")
	}

	if !l.remadeCheck(t.Context()) || set.ID != 202 {
		t.Fatalf("the check answered with the tier's set at %d; want it moved to 202 on GitHub's word", set.ID)
	}

	// NOTHING MORE TO PROVE: the fake names nothing after its first answer.
	if l.remadeCheck(t.Context()) || set.ID != 202 {
		t.Fatalf("a check that found nothing moved the set to %d", set.ID)
	}
}

// EVERY ONE OF A TIER'S SESSION OPTIONS REACHES ITS LISTENER (#2377): runTier passes sessionOpts by
// index, and one it dropped would leave the tier without its reopen, its source or its check, with every
// other test green.
func TestEverySessionOptReachesRunTier(t *testing.T) {
	t.Parallel()

	body, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatalf("read server.go: %v", err)
	}

	var s Server

	n := len(s.sessionOpts(&config.Tier{}, &ScaleSet{}, nil))

	for i := range n {
		if want := fmt.Sprintf("session[%d]", i); !strings.Contains(string(body), want) {
			t.Errorf("runTier passes no %s of sessionOpts' %d", want, n)
		}
	}
}
