package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// removalLedgerFake records what a removal asks of the ledger.
type removalLedgerFake struct {
	calls    []string
	beginErr error
	// open is the id of a removal already open, and empty for none; openErr fails its read.
	open    string
	openErr error
	// run is the run that last claimed a removal; claimErr refuses every claim; finished is the removal its run
	// finished; readErr fails every read back.
	run      string
	claimErr error
	finished string
	readErr  error
	// damaged reads every removal back as no record this ledger writes: a run with no window; badWindow reads it
	// back held by its own run, under a window no ledger writes, on its first read alone (the one right after the
	// claim), as reads counts them.
	damaged   bool
	badWindow bool
	reads     int
	// until is the window of the run that claimed it; deleting is whether that run moved it to deleting;
	// admitted is the removal as its admission or resume answered it.
	until    time.Time
	deleting bool
	admitted alloc.HomeRemoval
	// bound, when set, is the incarnation the removal a resume finds was admitted bound to, which the resume keeps
	// whatever the run read, as the ledger keeps it, with boundGuard.
	bound      string
	boundGuard alloc.HomeGuard
}

func (f *removalLedgerFake) BeginHomeRemoval(_ context.Context, org, user int64, backend, place, target, by string,
) (alloc.HomeRemoval, error) {
	f.calls = append(f.calls, "begin "+backend+" "+place+" "+by)
	if f.beginErr != nil {
		return alloc.HomeRemoval{}, f.beginErr
	}

	f.admitted = alloc.HomeRemoval{ID: "r1", Org: org, User: user, Backend: backend, Place: place, RequestedBy: by,
		RequestedAt: fakeRequestedAt, Open: true, Phase: alloc.HomeRemovalAdmitted, Target: target}

	return f.admitted, nil
}

func (f *removalLedgerFake) ResumeHomeRemoval(_ context.Context, id string, org, user int64, backend, place, target,
	by string,
) (alloc.HomeRemoval, error) {
	f.calls = append(f.calls, "resume "+id+" "+backend+" "+place+" "+by)
	if f.beginErr != nil {
		return alloc.HomeRemoval{}, f.beginErr
	}

	// AN OWNER'S REQUEST, resumed by the operator who carries it out, bound as it was admitted.
	if f.bound != "" {
		target = f.bound
	}

	f.admitted = alloc.HomeRemoval{ID: id, Org: org, User: user, Backend: backend, Place: place,
		RequestedBy: alloc.OwnerActor(user).String(), RequestedAt: fakeRequestedAt, Open: true,
		Phase: alloc.HomeRemovalAdmitted, Target: target}

	return f.admitted, nil
}

// BeginCephFSHomeRemoval is BeginHomeRemoval of a CephFS home, bound to guard as well (#2244).
func (f *removalLedgerFake) BeginCephFSHomeRemoval(ctx context.Context, org, user int64, place, incarnation string,
	guard alloc.HomeGuard, by string,
) (alloc.HomeRemoval, error) {
	r, err := f.BeginHomeRemoval(ctx, org, user, config.HomesCephFS, place, incarnation, by)
	if err == nil {
		f.admitted.Guard, r.Guard = guard, guard
	}

	return r, err
}

// ResumeCephFSHomeRemoval is ResumeHomeRemoval of a CephFS home; a removal it finds bound keeps the guard it was
// admitted with (boundGuard), as the ledger keeps it.
func (f *removalLedgerFake) ResumeCephFSHomeRemoval(ctx context.Context, id string, org, user int64, place,
	incarnation string, guard alloc.HomeGuard, by string,
) (alloc.HomeRemoval, error) {
	r, err := f.ResumeHomeRemoval(ctx, id, org, user, config.HomesCephFS, place, incarnation, by)
	if err == nil {
		if f.bound != "" {
			guard = f.boundGuard
		}

		f.admitted.Guard, r.Guard = guard, guard
	}

	return r, err
}

func (f *removalLedgerFake) OpenHomeRemoval(context.Context, int64, int64) (alloc.HomeRemoval, bool, error) {
	if f.openErr != nil {
		return alloc.HomeRemoval{}, false, f.openErr
	}

	if f.open != "" {
		return alloc.HomeRemoval{ID: f.open, Open: true}, true, nil
	}

	return alloc.HomeRemoval{}, false, nil
}

func (f *removalLedgerFake) FinishHomeRemoval(_ context.Context, id, by, detail string) error {
	f.calls = append(f.calls, "UNGUARDED finish "+id+" by "+by+": "+detail)

	return nil
}

func (f *removalLedgerFake) ClaimHomeRemovalRun(_ context.Context, id, target, run string, until time.Time) error {
	f.calls = append(f.calls, "claim "+id+" "+target)
	if f.claimErr != nil {
		return f.claimErr
	}

	// THE TARGET IT WAS ADMITTED WITH, as the ledger's query holds it.
	if target != f.admitted.Target {
		return alloc.ErrHomeRemovalRefused
	}

	f.run, f.until = run, until

	return nil
}

func (f *removalLedgerFake) ClaimCephFSHomeRemovalDeleting(_ context.Context, id, target, run string,
	until time.Time,
) error {
	// THE INCARNATION IT WAS ADMITTED FOR, as the ledger's query holds it (#2278).
	if target != f.admitted.Target {
		f.calls = append(f.calls, "deleting "+id+" of another incarnation")

		return alloc.ErrHomeRemovalRefused
	}

	if run != f.run {
		f.calls = append(f.calls, "deleting "+id+" by another run")

		return alloc.ErrHomeRemovalRefused
	}

	f.calls = append(f.calls, "deleting "+id)
	f.deleting = true

	// THE WINDOW EXTENDED TO THE LATER OF THE TWO, as the ledger's query extends it.
	if until.Round(0).After(f.until.Round(0)) {
		f.until = until
	}

	return nil
}

func (f *removalLedgerFake) NoteHomeRemovalOfRun(_ context.Context, id, run, detail string) error {
	if run != f.run {
		return alloc.ErrHomeRemovalRefused
	}

	f.calls = append(f.calls, "note "+id+" "+detail)

	return nil
}

func (f *removalLedgerFake) FinishHomeRemovalOfRun(_ context.Context, id, target, run, by, detail string) error {
	if run != f.run || target != f.admitted.Target {
		return alloc.ErrHomeRemovalRefused
	}

	f.calls = append(f.calls, "finish "+id+" by "+by+": "+detail)
	f.finished = id

	return nil
}

// HomeRemoval reads a removal back as the fake's run left it: done once finished, else open.
func (f *removalLedgerFake) HomeRemoval(_ context.Context, id string) (alloc.HomeRemoval, bool, error) {
	if f.readErr != nil {
		return alloc.HomeRemoval{}, false, f.readErr
	}

	if f.damaged {
		return alloc.HomeRemoval{ID: id, Org: 9, User: 10, Backend: config.HomesCephFS,
			Place: "cephfs fsid homes/billet", Open: true, Phase: alloc.HomeRemovalDeleting, Run: "lost"}, true, nil
	}

	// AS THE LEDGER WRITES ONE: its run and window as claimed, in the ledger's own timestamps, deleting once its
	// run moved it there, and removed once its run finished it, else open.
	r := f.admitted
	r.ID, r.Open, r.Phase = id, false, alloc.HomeRemovalAdmitted
	if f.run != "" {
		r.Run, r.AttemptedUntil = f.run, f.until.UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
	}

	f.reads++

	if f.badWindow && f.reads == 1 {
		r.AttemptedUntil = "soon"
	}

	if f.deleting {
		r.Phase = alloc.HomeRemovalDeleting
	}

	if f.finished == id {
		r.Removed, r.FinishedAt = true, "2026-12-17T09:00:00.000000000Z"
	} else {
		r.Open = true
	}

	return r, true, nil
}

func (f *removalLedgerFake) NoteHomeRemoval(_ context.Context, id, detail string) error {
	f.calls = append(f.calls, "UNGUARDED note "+id+" "+detail)

	return nil
}

// fakeRequestedAt is when the fake's removals were asked for, in the ledger's own timestamp.
const fakeRequestedAt = "2026-12-17T08:00:00.000000000Z"

// removerFake records what a removal asks of the cluster.
type removerFake struct {
	calls                   []string
	availableErr, removeErr error
	// absent is a home the cluster proves absent: read as none, and removed by nothing, as ceph.Homes answers it;
	// otherwise the home is there as homeFirst, with guard (#2244). asked is the incarnation Remove was asked for,
	// askedState the whole state, and removal the removal it was asked by.
	absent     bool
	guard      ceph.HomeState
	asked      string
	askedState ceph.HomeState
	removal    string
	// places are what Where answers, one a call, the last again once they run out.
	places []string
}

func (f *removerFake) Where(context.Context) (string, error) {
	f.calls = append(f.calls, "where")
	if len(f.places) == 0 {
		return "cephfs fsid homes/billet", nil
	}

	p := f.places[0]
	if len(f.places) > 1 {
		f.places = f.places[1:]
	}

	return p, nil
}

// testHomeNamespace is the namespace a test's cluster names a home's objects in.
const testHomeNamespace = "fsvolumens__billet_h0123456789abcdef0123456789abcdef"

func (f *removerFake) Namespace(o agentauth.Owner) string {
	f.calls = append(f.calls, fmt.Sprintf("namespace org %d user %d", o.Org, o.User))

	return testHomeNamespace
}

func (f *removerFake) RemovalAvailable(context.Context) error {
	f.calls = append(f.calls, "available")

	return f.availableErr
}

func (f *removerFake) State(context.Context, agentauth.Owner) (ceph.HomeState, error) {
	if f.absent {
		return ceph.HomeState{}, nil
	}

	return ceph.HomeState{Incarnation: homeFirst, Generation: f.guard.Generation, Guarded: f.guard.Guarded}, nil
}

func (f *removerFake) Remove(ctx context.Context, owner agentauth.Owner, admitted ceph.HomeState, removal string,
	ready func(context.Context) (context.Context, context.CancelFunc, error),
) error {
	f.asked, f.askedState, f.removal = admitted.Incarnation, admitted, removal

	// READY LAST, as the cluster's client asks it, and the removal sent only on its word.
	_, done, err := ready(ctx)
	if err != nil {
		return err
	}
	defer done()

	// A HOME ABSENT IS ANSWERED ABSENT, nothing sent, as ceph.Homes answers it.
	if f.absent {
		return nil
	}

	f.calls = append(f.calls, "remove "+owner.String())

	return f.removeErr
}

// A HOME IS RECORDED REMOVED ONLY ONCE THE CLUSTER PROVES IT GONE, AFTER ITS REMOVAL WAS
// ADMITTED (#1465): the cap first, which opens nothing when it is missing; the ledger's
// admission next, which removes nothing when it refuses; then the removal, recorded done on
// its proof and left open, saying why, on anything else.
func TestAHomeIsRecordedRemovedOnlyOnTheClustersProof(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	a, homes := &removalLedgerFake{}, &removerFake{}

	r, err := removeHomeOf(ctx, a, agrees{}, homes, 9, 10, "operator", "", time.Now, noSleep)
	if err != nil || r.Open || homes.asked != homeFirst {
		t.Fatalf("removeHome = %+v, %v, asked of %q; want it done, asked of the incarnation read, %s", r, err,
			homes.asked, homeFirst)
	}

	if !slices.Equal(homes.calls, []string{"available", "where", "where", "remove org 9 user 10", "where",
		"namespace org 9 user 10"}) ||
		len(a.calls) != 4 || a.calls[0] != "begin cephfs cephfs fsid homes/billet operator" ||
		a.calls[1] != "claim r1 "+homeFirst || a.calls[2] != "deleting r1" || !strings.HasPrefix(a.calls[3], "finish r1 ") {
		t.Fatalf("the cluster was asked %v and the ledger %v; want the cap, the admission, the run's claim and its "+
			"delete, the removal, then done by the run", homes.calls, a.calls)
	}

	// DONE SAYS THE HOME'S NAMESPACE IS UNCHECKED, by its name, since a raw object outlives the purge.
	if !strings.Contains(a.calls[3], "namespace "+testHomeNamespace+" is unchecked") ||
		!strings.Contains(a.calls[3], "-N "+testHomeNamespace+" ls") {
		t.Errorf("the removal was recorded %q; want its namespace named unchecked, with how to list it", a.calls[3])
	}

	// NO CAP OPENS NOTHING.
	a, homes = &removalLedgerFake{}, &removerFake{availableErr: ceph.ErrRemovalUnavailable}
	if _, err := removeHomeOf(ctx, a, agrees{}, homes, 9, 10, "operator", "", time.Now, noSleep); !errors.Is(err, ErrHomeRemovalUnavailable) ||
		len(a.calls) != 0 {
		t.Fatalf("a missing cap answered %v and asked the ledger %v; want unavailable and nothing opened", err, a.calls)
	}

	// A PROBE THAT COULD NOT TELL IS NOT READ AS A MISSING CAP, and opens nothing either.
	a, homes = &removalLedgerFake{}, &removerFake{availableErr: errors.New("signal: killed")}
	if _, err := removeHomeOf(ctx, a, agrees{}, homes, 9, 10, "operator", "", time.Now, noSleep); err == nil || errors.Is(err,
		ErrHomeRemovalUnavailable) || len(a.calls) != 0 {
		t.Fatalf("a probe that could not tell answered %v and asked the ledger %v", err, a.calls)
	}

	// A REFUSED ADMISSION REMOVES NOTHING.
	a, homes = &removalLedgerFake{beginErr: alloc.ErrHomeRemovalRefused}, &removerFake{}
	if _, err := removeHomeOf(ctx, a, agrees{}, homes, 9, 10, "operator", "", time.Now, noSleep); !errors.Is(err, alloc.ErrHomeRemovalRefused) ||
		slices.Contains(homes.calls, "remove org 9 user 10") {
		t.Fatalf("a refused admission answered %v and asked the cluster %v; want nothing removed", err, homes.calls)
	}

	// AN OPEN REMOVAL IS NAMED WHEN THE CAP IS GONE, since starts wait on it.
	a, homes = &removalLedgerFake{open: "r0"}, &removerFake{availableErr: ceph.ErrRemovalUnavailable}
	if r, err := removeHomeOf(ctx, a, agrees{}, homes, 9, 10, "operator", "", time.Now, noSleep); !errors.Is(err, ErrHomeRemovalUnavailable) ||
		r.ID != "r0" || !strings.Contains(err.Error(), "removal r0 is open") {
		t.Fatalf("a missing cap under an open removal answered %+v, %v; want it named", r, err)
	}

	// A PLACE MOVED BEFORE ANYTHING IS ASKED asks nothing: the cluster reached now is not the home's.
	a, homes = &removalLedgerFake{}, &removerFake{places: []string{"cephfs a homes/billet", "cephfs b homes/billet"}}
	if r, err := removeHomeOf(ctx, a, agrees{}, homes, 9, 10, "operator", "", time.Now, noSleep); err == nil || !r.Open ||
		slices.Contains(homes.calls, "remove org 9 user 10") {
		t.Fatalf("a removal whose place moved before it asked = %+v, %v, the cluster asked %v; want it open, nothing "+
			"removed", r, err, homes.calls)
	}

	// A PROOF TAKEN WHILE THE PLACE MOVED IS NO PROOF: the removal stays open.
	a, homes = &removalLedgerFake{}, &removerFake{places: []string{"cephfs a homes/billet", "cephfs a homes/billet",
		"cephfs b homes/billet"}}
	if r, err := removeHomeOf(ctx, a, agrees{}, homes, 9, 10, "operator", "", time.Now, noSleep); err == nil || !r.Open ||
		!slices.Contains(homes.calls, "remove org 9 user 10") || !strings.HasPrefix(a.calls[len(a.calls)-1], "note r1 ") {
		t.Fatalf("a removal proved after its place moved = %+v, %v, ledger %v; want it open", r, err, a.calls)
	}

	// A REMOVAL THAT COULD NOT BE PROVED STAYS OPEN, saying why.
	a, homes = &removalLedgerFake{}, &removerFake{removeErr: errors.New("the home could not be read")}

	r, err = removeHomeOf(ctx, a, agrees{}, homes, 9, 10, "operator", "", time.Now, noSleep)
	if err == nil || !r.Open || len(a.calls) != 4 || !strings.HasPrefix(a.calls[3], "note r1 ") ||
		!strings.Contains(a.calls[3], "the home could not be read") {
		t.Fatalf("an unproved removal = %+v, %v, ledger %v; want it open with its reason", r, err, a.calls)
	}
}

// A DEPLOYMENT WITH NO HOMES IS REFUSED BEFORE ANYTHING IS OPENED.
func TestAHomeRemovalIsRefusedWhereThereAreNoHomes(t *testing.T) {
	t.Parallel()

	if _, err := RemoveHome(t.Context(), &config.Config{Server: &config.ServerConfig{}}, nil, nil, 9, 10,
		"operator"); !errors.Is(err, ErrHomeRemovalUnavailable) {
		t.Fatalf("a deployment with no homes answered %v; want it unavailable", err)
	}
}

// A CEPHFS REMOVAL NAMED IS RESUMED, NEVER ADMITTED (#1465): the ledger is asked for that removal alone, and
// one it refuses removes nothing.
func TestACephFSRemovalNamedIsResumedNeverAdmitted(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	a, homes := &removalLedgerFake{}, &removerFake{}

	r, err := removeHomeOf(ctx, a, agrees{}, homes, 9, 10, "operator ana", "r9", time.Now, noSleep)
	if err != nil || r.ID != "r9" || r.Open || len(a.calls) != 4 ||
		a.calls[0] != "resume r9 cephfs cephfs fsid homes/billet operator ana" ||
		!strings.HasPrefix(a.calls[3], "finish r9 by operator ana: ") {
		t.Fatalf("removeHomeOf = %+v, %v, the ledger asked %v; want the owner's removal r9 resumed and finished by "+
			"operator ana", r, err, a.calls)
	}

	// NO ONE THE TRAIL CAN NAME: refused before the cluster is asked anything.
	a, homes = &removalLedgerFake{}, &removerFake{}

	if _, err := removeHomeOf(ctx, a, agrees{}, homes, 9, 10, " ", "", time.Now, noSleep); !errors.Is(err, alloc.ErrHomeRemovalRefused) ||
		len(homes.calls) != 0 || len(a.calls) != 0 {
		t.Fatalf("a removal by no one: %v, the cluster asked %v, the ledger %v; want it refused, nothing asked", err,
			homes.calls, a.calls)
	}

	// THE CAP MISSING: the one named, never another, is what is said, and a read that failed is said as that.
	for name, tc := range map[string]struct {
		ledger *removalLedgerFake
		says   string
		unread bool
	}{
		"another open": {&removalLedgerFake{open: "r2"}, "the owner's open removal is r2", false},
		"none open":    {&removalLedgerFake{}, "the owner has no open removal", false},
		"the read that fails": {&removalLedgerFake{openErr: errors.New("the ledger is away")}, "whether removal r9 is open could not be read",
			true},
	} {
		homes = &removerFake{availableErr: ceph.ErrRemovalUnavailable}

		_, err := removeHomeOf(ctx, tc.ledger, agrees{}, homes, 9, 10, "operator ana", "r9", time.Now, noSleep)
		if err == nil || !strings.Contains(err.Error(), tc.says) || errors.Is(err, alloc.ErrHomeRemovalRefused) ==
			tc.unread || slices.Contains(homes.calls, "remove org 9 user 10") {
			t.Errorf("%s, no cap, r9 named: %v; want it saying %q, refused %t, nothing removed", name, err, tc.says,
				!tc.unread)
		}
	}

	// NONE NAMED, THE LEDGER UNREAD: said as that, never as no removal open.
	a, homes = &removalLedgerFake{openErr: errors.New("the ledger is away")},
		&removerFake{availableErr: ceph.ErrRemovalUnavailable}

	if _, err := removeHomeOf(ctx, a, agrees{}, homes, 9, 10, "operator ana", "", time.Now, noSleep); err == nil ||
		!strings.Contains(err.Error(), "whether a removal of the owner's home is open could not be read") {
		t.Fatalf("no cap and the ledger unread: %v; want it saying the open removal could not be read", err)
	}

	// A NAME THE TRAIL CANNOT HOLD: refused before the cluster is asked.
	a, homes = &removalLedgerFake{}, &removerFake{}

	if _, err := removeHomeOf(ctx, a, agrees{}, homes, 9, 10, "operator \xff", "r9", time.Now, noSleep); !errors.Is(err,
		alloc.ErrHomeRemovalRefused) || len(homes.calls) != 0 {
		t.Fatalf("a removal by an invalid name: %v, the cluster asked %v; want it refused, nothing asked", err,
			homes.calls)
	}

	a, homes = &removalLedgerFake{beginErr: fmt.Errorf("%w: removal r9 is not open", alloc.ErrHomeRemovalRefused)},
		&removerFake{}

	if _, err := removeHomeOf(ctx, a, agrees{}, homes, 9, 10, "operator", "r9", time.Now, noSleep); !errors.Is(err, alloc.ErrHomeRemovalRefused) ||
		slices.Contains(homes.calls, "remove org 9 user 10") {
		t.Fatalf("a refused resume: %v, the cluster asked %v; want it refused, nothing removed", err, homes.calls)
	}
}

// heldRemover is a cluster whose removal waits, inside the run that asked it, until it is let go, and records
// the deadline it was asked under.
type heldRemover struct {
	mu       sync.Mutex
	entered  chan struct{}
	release  chan struct{}
	deadline time.Time
	left     time.Duration
	removed  int
	// where, when set, is the place the cluster is reached at now; asked is the incarnation its last removal was
	// asked of.
	where string
	asked string
}

func (*heldRemover) RemovalAvailable(context.Context) error { return nil }

func (*heldRemover) Namespace(agentauth.Owner) string { return testHomeNamespace }

func (h *heldRemover) Where(context.Context) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.where != "" {
		return h.where, nil
	}

	return "cephfs fsid homes/billet", nil
}

// State is the home there, which a held remover's removal is asked of.
func (*heldRemover) State(context.Context, agentauth.Owner) (ceph.HomeState, error) {
	return ceph.HomeState{Incarnation: homeFirst}, nil
}

func (h *heldRemover) Remove(ctx context.Context, _ agentauth.Owner, admitted ceph.HomeState, _ string,
	ready func(context.Context) (context.Context, context.CancelFunc, error),
) error {
	incarnation := admitted.Incarnation

	h.mu.Lock()
	h.asked = incarnation
	h.mu.Unlock()

	// READY LAST, and the removal sent under the context it answers.
	ctx, done, err := ready(ctx)
	if err != nil {
		return err
	}
	defer done()

	h.mu.Lock()
	h.removed++
	h.deadline, _ = ctx.Deadline()
	h.left = time.Until(h.deadline)
	h.mu.Unlock()

	if h.entered != nil {
		close(h.entered)
		<-h.release
	}

	return ctx.Err()
}

// A CEPHFS REMOVAL IS HELD BY ITS RUN (#2274): while one run asks the cluster, another run and an abandon are
// each refused and remove nothing; the cluster is asked only before a deadline that ends inside the window the
// run recorded, so a run that waited past it asks nothing; and an abandon once that window has passed takes it.
func TestACephFSRemovalIsHeldByItsRun(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()

	held := &heldRemover{entered: make(chan struct{}), release: make(chan struct{})}

	// THE RUN LET GO HOWEVER THE TEST ENDS, so a failure before its release leaves no run waiting.
	var once sync.Once

	release := func() { once.Do(func() { close(held.release) }) }
	t.Cleanup(release)

	type answer struct {
		r   alloc.HomeRemoval
		err error
	}

	done := make(chan answer, 1)

	go func() {
		r, err := removeHomeOf(ctx, f.a, agrees{}, held, 9, 10, "operator ana", "", f.clock.now, f.sleepFor)
		done <- answer{r, err}
	}()

	// THE RUN REACHES THE CLUSTER, or ends first, and says why.
	select {
	case <-held.entered:
	case got := <-done:
		t.Fatalf("the run ended before it asked the cluster: %+v, %v", got.r, got.err)
	}

	open, found, err := f.a.OpenHomeRemoval(ctx, 9, 10)
	if err != nil || !found || open.Run == "" || open.Phase != alloc.HomeRemovalDeleting {
		t.Fatalf("the removal while its run asks the cluster reads %+v, %t, %v; want it held by the run, deleting",
			open, found, err)
	}

	until, err := open.Window()
	if err != nil {
		t.Fatal(err)
	}

	// THE CLUSTER ASKED ONLY BEFORE THE WINDOW ENDS, each in its own clock: the window a step's fence past the
	// ledger's clock, and the cluster's deadline, on the real clock, at most a step's bound off when it was asked,
	// which is less than the fence.
	if window := until.Sub(f.clock.now()); window <= removalStepBound {
		t.Errorf("the run's window ends %v past the ledger's clock; want more than the deadline's bound, %v", window,
			removalStepBound)
	}

	if held.deadline.IsZero() || held.left <= 0 || held.left > removalStepBound {
		t.Errorf("the cluster was asked under deadline %v (%v left); want one at most %v off", held.deadline, held.left,
			removalStepBound)
	}

	// ANOTHER RUN, and an abandon, while it holds it: refused, nothing removed.
	other := &heldRemover{}

	if got, err := removeHomeOf(ctx, f.a, agrees{}, other, 9, 10, "operator bo", "", f.clock.now, f.sleepFor); !errors.Is(err,
		alloc.ErrHomeRemovalRefused) || other.removed != 0 || got.Run != open.Run {
		t.Errorf("a second run while the first holds the removal: %+v, %v, %d removals; want it refused, none, the "+
			"removal answered as it stands, held by the first", got, err, other.removed)
	}

	waited := false

	if err := abandonHomeRemoval(ctx, f.a, nil, open.ID, "operator cy", false, f.clock.now,
		func(context.Context, time.Duration) error { waited = true; return nil }); !errors.Is(err,
		alloc.ErrHomeRemovalRefused) || waited {
		t.Errorf("an abandon while a run holds the removal: %v (waited %t); want it refused at once", err, waited)
	}

	release()

	got := <-done
	if got.err != nil || got.r.Open {
		t.Fatalf("the run: %+v, %v; want the removal done", got.r, got.err)
	}

	events, err := f.a.HomeRemovalEvents(ctx, 9, 10, 10)
	if err != nil || len(events) != 2 || events[0].Kind != alloc.HomeRemovalCarriedOut ||
		events[0].Actor.Name != "operator ana" {
		t.Fatalf("the trail reads %+v, %v; want the removal carried out by the run's operator", events, err)
	}
}

// AN ABANDON OF A CEPHFS REMOVAL HOLDS IT AND WAITS OUT A STEP (#2274), as an EFS removal's does: refused
// while a run's window is open, then, once it has passed, claimed by the abandon, held a step's whole window,
// and abandoned only while the abandon still holds it.
func TestAnAbandonOfACephFSRemovalHoldsItAndWaitsOutAStep(t *testing.T) {
	t.Parallel()

	for _, deleting := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleting=%t", deleting), func(t *testing.T) {
			t.Parallel()

			f := newRunFixture(t)
			ctx := t.Context()

			r, err := f.a.BeginHomeRemoval(ctx, 9, 10, config.HomesCephFS, "cephfs fsid homes/billet", homeFirst,
				"operator ana")
			if err != nil {
				t.Fatal(err)
			}

			// A RUN THAT CLAIMED IT AND STOPPED, admitted or at its delete: its window open.
			if err := f.a.ClaimHomeRemovalRun(ctx, r.ID, homeFirst, "earlier", f.clock.now().Add(removalStepFence)); err != nil {
				t.Fatal(err)
			}

			if deleting {
				if err := f.a.ClaimCephFSHomeRemovalDeleting(ctx, r.ID, r.Target, "earlier",
					f.clock.now().Add(removalStepFence)); err != nil {
					t.Fatal(err)
				}
			}

			sleep := func(context.Context, time.Duration) error { return nil }

			if err := abandonHomeRemoval(ctx, f.a, nil, r.ID, "operator cy", false, f.clock.now, sleep); !errors.Is(err,
				alloc.ErrHomeRemovalRefused) {
				t.Fatalf("an abandon inside a run's window: %v; want it refused", err)
			}

			f.past()

			var (
				slept   []time.Duration
				holding alloc.HomeRemoval
			)

			if err := abandonHomeRemoval(ctx, f.a, nil, r.ID, "operator cy", false, f.clock.now,
				func(_ context.Context, d time.Duration) error {
					slept = append(slept, d)
					holding = removalOf(t, f.a, 10, r.ID)

					// A RUN ASKED WHILE THE ABANDON WAITS: refused, the abandon's claim held.
					if _, err := removeHomeOf(ctx, f.a, agrees{}, &heldRemover{}, 9, 10, "operator bo", "", f.clock.now,
						f.sleepFor); !errors.Is(err, alloc.ErrHomeRemovalRefused) {
						t.Errorf("a run while the abandon waits: %v; want it refused", err)
					}

					f.clock.advance(d)

					return nil
				}); err != nil {
				t.Fatalf("an abandon past the window: %v", err)
			}

			if !holding.Open || !strings.HasPrefix(holding.Run, alloc.AbandonRunPrefix) {
				t.Errorf("while the abandon waited the removal read %+v; want it open, held by the abandon", holding)
			}

			got := removalOf(t, f.a, 10, r.ID)
			if got.Open || !got.Abandoned || !slices.Equal(slept, []time.Duration{removalStepFence}) ||
				!strings.HasPrefix(got.Run, alloc.AbandonRunPrefix) {
				t.Fatalf("the removal reads %+v, the abandon slept %v; want it abandoned under the abandon's own "+
					"claim, after a step's whole window", got, slept)
			}

			if _, err := got.Window(); err != nil {
				t.Errorf("the abandoned removal reads %v; want it as the ledger writes one", err)
			}
		})
	}
}

// clockJumpLedger is a ledger whose clock jumps forward by jump as a run's delete is claimed, as a host's wall
// clock may step while the run's monotonic deadline stands.
type clockJumpLedger struct {
	*alloc.Allocator
	clock *tokenClock
	jump  time.Duration
}

func (l clockJumpLedger) ClaimCephFSHomeRemovalDeleting(ctx context.Context, id, target, run string, until time.Time) error {
	err := l.Allocator.ClaimCephFSHomeRemovalDeleting(ctx, id, target, run, until)
	l.clock.advance(l.jump)

	return err
}

// A RUN WHOSE CLAIM PASSED BY THE WALL CLOCK ASKS THE CLUSTER NOTHING (#2274): its deadline is monotonic, and
// a wall clock stepped past its window between its delete's claim and the cluster's ask is read again just
// before it, so nothing is asked, and the removal stays open for the next run.
func TestARunWhoseClaimPassedByTheWallClockAsksNothing(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	homes := &heldRemover{}

	for _, jump := range []time.Duration{removalStepBound, removalStepFence + time.Second} {
		f.past()

		r, err := removeHomeOf(ctx, clockJumpLedger{f.a, f.clock, jump}, agrees{}, homes, 9, 10, "operator ana", "",
			f.clock.now, f.sleepFor)
		if err == nil || homes.removed != 0 || !r.Open {
			t.Fatalf("a run whose wall clock stepped %v: %+v, %v, %d asks of the cluster; want it refused, nothing "+
				"asked, the removal open", jump, r, err, homes.removed)
		}
	}

	// A STEP OF PART OF IT: the cluster asked, under no more than what the wall clock leaves.
	f.past()

	jumped := 60 * time.Second
	part := &heldRemover{}

	if _, err := removeHomeOf(ctx, clockJumpLedger{f.a, f.clock, jumped}, agrees{}, part, 9, 10, "operator ana", "",
		f.clock.now, f.sleepFor); err != nil || part.removed != 1 || part.deadline.IsZero() || part.left <= 0 ||
		part.left > removalStepBound-jumped+time.Second {
		t.Fatalf("a run whose wall clock stepped %v: %v, %d asks, %v left; want the cluster asked once under at most "+
			"%v", jumped, err, part.removed, part.left, removalStepBound-jumped)
	}
}

// A RUN THAT LOST ITS CLAIM RECORDS NOTHING (#2274): another run that claimed the removal once the first's
// window passed carries it out and records it, and the first's finish, once its cluster answers, is refused;
// the trail says the second's operator alone carried it out.
func TestARunThatLostItsClaimRecordsNothing(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()

	held := &heldRemover{entered: make(chan struct{}), release: make(chan struct{})}

	var once sync.Once

	release := func() { once.Do(func() { close(held.release) }) }
	t.Cleanup(release)

	type answer struct {
		r   alloc.HomeRemoval
		err error
	}

	done := make(chan answer, 1)

	go func() {
		r, err := removeHomeOf(ctx, f.a, agrees{}, held, 9, 10, "operator ana", "", f.clock.now, f.sleepFor)
		done <- answer{r, err}
	}()

	select {
	case <-held.entered:
	case got := <-done:
		t.Fatalf("the first run ended before it asked the cluster: %+v, %v", got.r, got.err)
	}

	// THE FIRST'S WINDOW PASSES; A SECOND CARRIES IT OUT.
	f.past()

	second, err := removeHomeOf(ctx, f.a, agrees{}, &heldRemover{}, 9, 10, "operator bo", "", f.clock.now, f.sleepFor)
	if err != nil || second.Open {
		t.Fatalf("the second run: %+v, %v; want the removal done", second, err)
	}

	release()

	first := <-done
	if first.err != nil || !first.r.Removed || first.r.Run != second.Run {
		t.Errorf("the first run answers %+v, %v; want the removal done as it stands, by the other run %s, and no "+
			"error, its own finish lost to that run's", first.r, first.err, second.Run)
	}

	events, err := f.a.HomeRemovalEvents(ctx, 9, 10, 10)
	if err != nil {
		t.Fatal(err)
	}

	var carried []string

	for _, e := range events {
		if e.Kind == alloc.HomeRemovalCarriedOut {
			carried = append(carried, e.Actor.Name)
		}
	}

	if !slices.Equal(carried, []string{"operator bo"}) {
		t.Errorf("the trail says the removal was carried out by %v; want operator bo alone", carried)
	}
}

// A RUN'S TIME LEFT IS SPENT BY A STALL AFTER IT IS READ (#2274): the deadline the cluster is asked under is the
// instant the time left was read plus it, so a stall between reading it and asking spends it, rather than
// starting it afresh. The wall clock steps first, so the time left is shorter than the run's own deadline, which
// would otherwise bound the ask whatever became of the time left.
func TestARunsTimeLeftIsSpentByAStall(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	homes := &heldRemover{}

	const (
		jump  = 60 * time.Second
		stall = 2 * time.Second
	)

	// THE RUN'S THIRD READ OF THE CLOCK (after its claim's and its delete's), the one its ask takes the time left
	// from, stalls before answering.
	var reads int

	clock := func() time.Time {
		reads++
		if reads == 3 {
			time.Sleep(stall)
		}

		return f.clock.now()
	}

	if _, err := removeHomeOf(ctx, clockJumpLedger{f.a, f.clock, jump}, agrees{}, homes, 9, 10, "operator ana", "",
		clock, f.sleepFor); err != nil || homes.removed != 1 {
		t.Fatalf("the run: %v, %d asks; want it done", err, homes.removed)
	}

	if want := removalStepBound - jump - stall + time.Second/2; homes.left <= 0 || homes.left > want {
		t.Errorf("the cluster was asked with %v left after a %v step and a %v stall; want the stall spent from the "+
			"time left, at most %v", homes.left, jump, stall, want)
	}
}

// A RUN SUPERSEDED WHILE IT ASKED RECORDS NOTHING OVER THE RUN THAT HOLDS THE REMOVAL (#2274): its finish, held
// to its own run, is refused while another run holds the still-open removal inside its own ask, which then
// carries it out, and the trail says that run's operator alone carried it out.
func TestARunSupersededWhileItAskedRecordsNothing(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()

	type answer struct {
		r   alloc.HomeRemoval
		err error
	}

	// start runs a removal by by, the cluster held, and answers what it ends with and the one way to let it go.
	start := func(by string, held *heldRemover) (chan answer, func()) {
		done := make(chan answer, 1)

		var once sync.Once

		release := func() { once.Do(func() { close(held.release) }) }
		t.Cleanup(release)

		go func() {
			r, err := removeHomeOf(ctx, f.a, agrees{}, held, 9, 10, by, "", f.clock.now, f.sleepFor)
			done <- answer{r, err}
		}()

		select {
		case <-held.entered:
		case got := <-done:
			t.Fatalf("%s's run ended before it asked the cluster: %+v, %v", by, got.r, got.err)
		}

		return done, release
	}

	first := &heldRemover{entered: make(chan struct{}), release: make(chan struct{})}
	firstDone, releaseFirst := start("operator ana", first)

	f.past()

	second := &heldRemover{entered: make(chan struct{}), release: make(chan struct{})}
	secondDone, releaseSecond := start("operator bo", second)

	holder, found, err := f.a.OpenHomeRemoval(ctx, 9, 10)
	if err != nil || !found || holder.Run == "" {
		t.Fatalf("the removal while the second run asks reads %+v, %t, %v", holder, found, err)
	}

	releaseFirst()

	got := <-firstDone
	if !errors.Is(got.err, ErrHomeGoneUnrecorded) || !got.r.Open || got.r.Run != holder.Run {
		t.Fatalf("the first run, superseded: %+v, %v; want its finish refused, the removal open under the second's "+
			"run %s", got.r, got.err, holder.Run)
	}

	releaseSecond()

	if got := <-secondDone; got.err != nil || got.r.Open || !got.r.Removed {
		t.Fatalf("the second run: %+v, %v; want the removal done", got.r, got.err)
	}

	events, err := f.a.HomeRemovalEvents(ctx, 9, 10, 10)
	if err != nil {
		t.Fatal(err)
	}

	var carried []string

	for _, e := range events {
		if e.Kind == alloc.HomeRemovalCarriedOut {
			carried = append(carried, e.Actor.Name)
		}
	}

	if !slices.Equal(carried, []string{"operator bo"}) {
		t.Errorf("the trail says the removal was carried out by %v; want operator bo alone", carried)
	}
}

// A CEPHFS RUN READS ITS REMOVAL BACK AS THE LEDGER WRITES ONE (#2274): one that reads back damaged is said so,
// never taken for done, whatever the run itself did.
func TestACephFSRunReadsItsRemovalBackAsTheLedgerWritesOne(t *testing.T) {
	t.Parallel()

	a, homes := &removalLedgerFake{damaged: true}, &removerFake{}

	if _, err := removeHomeOf(t.Context(), a, agrees{}, homes, 9, 10, "operator ana", "", time.Now, noSleep); !errors.Is(err,
		alloc.ErrHomeRemovalDamaged) {
		t.Fatalf("a run whose removal reads back damaged: %v; want it said so", err)
	}
}

// racingClaimLedger is a ledger on which another run carries the removal out just before this run claims it.
type racingClaimLedger struct {
	*alloc.Allocator
	before func()
}

func (l racingClaimLedger) ClaimHomeRemovalRun(ctx context.Context, id, target, run string, until time.Time) error {
	l.before()

	return l.Allocator.ClaimHomeRemovalRun(ctx, id, target, run, until)
}

// A RUN WHOSE CLAIM IS REFUSED ANSWERS THE REMOVAL AS IT STANDS (#2274): another run carried it out between
// this run's admission and its claim, so this one asks the cluster nothing and answers the removal done.
func TestARunWhoseClaimIsRefusedAnswersTheRemovalAsItStands(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	homes := &heldRemover{}

	other := func() {
		if _, err := removeHomeOf(ctx, f.a, agrees{}, &heldRemover{}, 9, 10, "operator bo", "", f.clock.now, f.sleepFor); err != nil {
			t.Errorf("the other run: %v", err)
		}
	}

	got, err := removeHomeOf(ctx, racingClaimLedger{f.a, other}, agrees{}, homes, 9, 10, "operator ana", "", f.clock.now, f.sleepFor)
	if !errors.Is(err, alloc.ErrHomeRemovalRefused) || homes.removed != 0 || got.Open || !got.Removed {
		t.Fatalf("a run whose claim was refused: %+v, %v, %d asks; want it refused, nothing asked, the removal "+
			"answered done as it stands", got, err, homes.removed)
	}
}

// noSleep is a wait that waits for nothing.
func noSleep(context.Context, time.Duration) error { return nil }

// sleepFor is a wait on the fixture's clock: it moves the clock on by d.
func (f *runFixture) sleepFor(ctx context.Context, d time.Duration) error {
	f.clock.advance(d)

	return ctx.Err()
}

// stagedDeleting is a CephFS removal of owner 9/10 left at deleting by an earlier run whose window has passed.
func (f *runFixture) stagedDeleting(t *testing.T) alloc.HomeRemoval {
	t.Helper()

	ctx := t.Context()

	r, err := f.a.BeginHomeRemoval(ctx, 9, 10, config.HomesCephFS, "cephfs fsid homes/billet", homeFirst, "operator ana")
	if err == nil {
		err = f.a.ClaimHomeRemovalRun(ctx, r.ID, homeFirst, "earlier", f.clock.now().Add(removalStepFence))
	}

	if err == nil {
		err = f.a.ClaimCephFSHomeRemovalDeleting(ctx, r.ID, r.Target, "earlier", f.clock.now().Add(removalStepFence))
	}

	if err != nil {
		t.Fatal(err)
	}

	f.past()

	return r
}

// A TAKEOVER OF A DELETING REMOVAL WAITS A STEP FIRST (#2274): a run that takes over a removal another run left
// deleting waits a step's whole window, holding it under its own claim, before it asks the cluster anything; a run
// asked meanwhile is refused.
func TestATakeoverOfADeletingRemovalWaitsAStepFirst(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	r := f.stagedDeleting(t)
	homes := &heldRemover{}

	var (
		waited  []time.Duration
		holding alloc.HomeRemoval
	)

	sleep := func(ctx context.Context, d time.Duration) error {
		waited = append(waited, d)
		holding = removalOf(t, f.a, 10, r.ID)

		if homes.removed != 0 {
			t.Error("the cluster was asked before the takeover's wait")
		}

		if _, err := removeHomeOf(ctx, f.a, agrees{}, &heldRemover{}, 9, 10, "operator bo", "", f.clock.now,
			noSleep); !errors.Is(err, alloc.ErrHomeRemovalRefused) {
			t.Errorf("a run while the takeover waits: %v; want it refused", err)
		}

		return f.sleepFor(ctx, d)
	}

	got, err := removeHomeOf(ctx, f.a, agrees{}, homes, 9, 10, "operator ana", "", f.clock.now, sleep)
	if err != nil || !got.Removed || homes.removed != 1 || homes.asked != homeFirst {
		t.Fatalf("the takeover: %+v, %v, %d asks of %q; want it done, the cluster asked once, of %s", got, err,
			homes.removed, homes.asked, homeFirst)
	}

	if !slices.Equal(waited, []time.Duration{removalStepFence}) || holding.Run == "" || holding.Run == "earlier" ||
		!holding.Open {
		t.Errorf("the takeover waited %v, the removal reading %+v meanwhile; want a step's whole window, held by its "+
			"own run", waited, holding)
	}
}

// A RUN THAT FINDS ITS REMOVAL MOVED TO DELETING SINCE IT READ IT ASKS NOTHING (#2274): another run moved it
// there between this run's read and its claim, and this run did not wait for that one, so it asks the cluster
// nothing and says to run the command again.
func TestARunThatFindsItsRemovalMovedToDeletingAsksNothing(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	homes := &heldRemover{}

	// THE OTHER RUN, made two windows back by the clock and put back, so its window has passed by the time this
	// run claims, which judges its own window by a clock it read before this.
	moved := func() {
		f.clock.advance(-2 * removalStepFence)
		defer f.clock.advance(2 * removalStepFence)

		open, _, err := f.a.OpenHomeRemoval(ctx, 9, 10)
		if err == nil {
			err = f.a.ClaimHomeRemovalRun(ctx, open.ID, open.Target, "between", f.clock.now().Add(removalStepFence))
		}

		if err == nil {
			err = f.a.ClaimCephFSHomeRemovalDeleting(ctx, open.ID, open.Target, "between", f.clock.now().Add(removalStepFence))
		}

		if err != nil {
			t.Errorf("the other run: %v", err)
		}
	}

	got, err := removeHomeOf(ctx, racingClaimLedger{f.a, moved}, agrees{}, homes, 9, 10, "operator ana", "", f.clock.now,
		f.sleepFor)
	if !errors.Is(err, alloc.ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "moved removal") ||
		homes.removed != 0 || !got.Open {
		t.Fatalf("a run that found its removal moved to deleting: %+v, %v, %d asks; want it refused as moved since "+
			"it was read, nothing asked, the removal open", got, err, homes.removed)
	}
}

// refusingDeleteLedger is a ledger that refuses every run's delete claim, with time left on its window.
type refusingDeleteLedger struct{ *alloc.Allocator }

func (refusingDeleteLedger) ClaimCephFSHomeRemovalDeleting(context.Context, string, string, string,
	time.Time,
) error {
	return fmt.Errorf("%w: the delete's claim was refused", alloc.ErrHomeRemovalRefused)
}

// A RUN WHOSE DELETE'S CLAIM IS REFUSED ASKS NOTHING (#2274): its first claim held, its delete's refused, it asks
// the cluster nothing, records nothing done, and the removal stays open.
func TestARunWhoseDeletesClaimIsRefusedAsksNothing(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	homes := &heldRemover{}

	got, err := removeHomeOf(ctx, refusingDeleteLedger{f.a}, agrees{}, homes, 9, 10, "operator ana", "", f.clock.now,
		f.sleepFor)
	if !errors.Is(err, alloc.ErrHomeRemovalRefused) || homes.removed != 0 || !got.Open ||
		got.Phase != alloc.HomeRemovalAdmitted {
		t.Fatalf("a run whose delete's claim was refused: %+v, %v, %d asks; want it refused, nothing asked, the "+
			"removal open and admitted", got, err, homes.removed)
	}
}

// A TAKEOVER SUPERSEDED WHILE IT WAITS ASKS NOTHING (#2274): its claim passed while it waited, another run
// claimed the removal, and the takeover's delete, held to its own run, is refused, the cluster asked nothing and
// the other run's claim left as it was.
func TestATakeoverSupersededWhileItWaitsAsksNothing(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	r := f.stagedDeleting(t)
	homes := &heldRemover{}

	var intruder alloc.HomeRemoval

	sleep := func(ctx context.Context, d time.Duration) error {
		// PAST THE TAKEOVER'S WHOLE CLAIM, then another run's claim of its own.
		f.clock.advance(d + removalStepFence + time.Second)

		if err := f.a.ClaimHomeRemovalRun(ctx, r.ID, r.Target, "intruder", f.clock.now().Add(removalStepFence)); err != nil {
			t.Errorf("the other run's claim: %v", err)
		}

		intruder = removalOf(t, f.a, 10, r.ID)

		return ctx.Err()
	}

	_, err := removeHomeOf(ctx, f.a, agrees{}, homes, 9, 10, "operator ana", "", f.clock.now, sleep)
	if !errors.Is(err, alloc.ErrHomeRemovalRefused) || homes.removed != 0 {
		t.Fatalf("a takeover superseded while it waited: %v, %d asks; want it refused, nothing asked", err,
			homes.removed)
	}

	if now := removalOf(t, f.a, 10, r.ID); now.Run != "intruder" || now.AttemptedUntil != intruder.AttemptedUntil ||
		now.Detail != intruder.Detail || !now.Open {
		t.Errorf("the removal reads %+v; want the other run's claim as it made it, %+v", now, intruder)
	}
}

// A RUN WHOSE CLAIM READS BACK DAMAGED ASKS NOTHING (#2274): its own run, under a window no ledger writes, is no
// claim it may act on, so the cluster is asked nothing and the record is said damaged.
func TestARunWhoseClaimReadsBackDamagedAsksNothing(t *testing.T) {
	t.Parallel()

	a, homes := &removalLedgerFake{badWindow: true}, &removerFake{}

	_, err := removeHomeOf(t.Context(), a, agrees{}, homes, 9, 10, "operator ana", "", time.Now, noSleep)
	if !errors.Is(err, alloc.ErrHomeRemovalDamaged) || slices.Contains(homes.calls, "remove org 9 user 10") ||
		slices.Contains(a.calls, "deleting r1") {
		t.Fatalf("a run whose claim reads back damaged: %v, the cluster asked %v, the ledger %v; want it said "+
			"damaged, no delete claimed, nothing removed", err, homes.calls, a.calls)
	}
}

// A RUN WHOSE HOST SLEPT PAST ITS WINDOW ASKS NOTHING (#2274): the wall clock steps past the run's window after
// its time left was read and before the cluster is asked, as a suspended host's would while its monotonic clock
// stood still, and the final check, reading the wall clock again, refuses the ask.
func TestARunWhoseHostSleptPastItsWindowAsksNothing(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	homes := &heldRemover{}

	// THE RUN'S FOURTH READ OF THE CLOCK (after its claim's, its delete's and its time left's), its final
	// check's, finds the wall clock a whole window on.
	var reads int

	clock := func() time.Time {
		reads++
		if reads == 4 {
			f.clock.advance(removalStepFence)
		}

		return f.clock.now()
	}

	got, err := removeHomeOf(ctx, f.a, agrees{}, homes, 9, 10, "operator ana", "", clock, f.sleepFor)
	if err == nil || homes.removed != 0 || !got.Open || reads < 4 {
		t.Fatalf("a run whose host slept past its window: %+v, %v, %d asks, %d reads of the clock; want it refused, "+
			"nothing asked, the removal open", got, err, homes.removed, reads)
	}
}

// A RUN'S DELETE EXTENDS ITS WINDOW FROM ITS OWN TIME (#2274): a minute spent between the run's claim and its
// delete's claim does not shorten what its delete is given; the window ends a step's fence past the delete's
// own time, and the cluster's deadline fits inside it.
func TestARunsDeleteExtendsItsWindowFromItsOwnTime(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	homes := &heldRemover{}

	// THE DELETE'S OWN TIME: the run reads the clock for its delete's window after the minute has passed.
	var reads int

	clock := func() time.Time {
		reads++
		if reads == 2 {
			f.clock.advance(time.Minute)
		}

		return f.clock.now()
	}

	got, err := removeHomeOf(ctx, f.a, agrees{}, homes, 9, 10, "operator ana", "", clock, f.sleepFor)
	if err != nil || !got.Removed || homes.removed != 1 {
		t.Fatalf("the run: %+v, %v, %d asks; want it done", got, err, homes.removed)
	}

	want := f.clock.now().Add(removalStepFence).UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
	if got.AttemptedUntil != want || homes.left <= 0 || homes.left > removalStepBound {
		t.Errorf("the run's window ends %s and the cluster was asked with %v left; want %s, a step's fence past the "+
			"delete's own time, and at most %v left", got.AttemptedUntil, homes.left, want, removalStepBound)
	}
}

// expiredContext is a context whose deadline has passed and whose cancellation has not been delivered, as a timer
// that has not yet run leaves one.
type expiredContext struct{ context.Context }

func (expiredContext) Deadline() (time.Time, bool) { return time.Now().Add(-time.Second), true }

// A RUN READS ITS DEADLINE ITSELF BEFORE IT ASKS (#2274): a context whose deadline has passed, its cancellation
// not yet delivered, with time still left by the wall clock, asks the cluster nothing.
func TestARunReadsItsDeadlineItselfBeforeItAsks(t *testing.T) {
	t.Parallel()

	homes := &heldRemover{}
	now := time.Now()
	removal := alloc.HomeRemoval{ID: "r1", Place: "cephfs fsid homes/billet", Target: homeFirst}

	err := askCephFSRemoval(expiredContext{t.Context()}, homes, removal, homeFirst, 9, 10,
		now.Add(removalStepFence), func() time.Time { return now }, func(context.Context) error { return nil })
	if err == nil || homes.removed != 0 {
		t.Fatalf("an ask under a passed deadline not yet delivered: %v, %d asks; want it refused, nothing asked", err,
			homes.removed)
	}
}

// A RUN WHOSE HOST SLEPT PART OF ITS WINDOW ASKS UNDER WHAT IS LEFT (#2274): the wall clock steps on a hundred
// seconds between the time left being read and the final check, as a suspended host's would while its monotonic
// deadline stood still, and the ask is held to what the wall clock leaves, never to the deadline from before.
func TestARunWhoseHostSleptPartOfItsWindowAsksUnderWhatIsLeft(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	homes := &heldRemover{}

	// THE PLACE'S READS, each with what its deadline left, the last the proof's after the removal.
	var lefts []time.Duration

	live := liveRemover{homes, &lefts}

	const (
		slept = 100 * time.Second
		stall = 2 * time.Second
	)

	// THE FINAL READ OF THE CLOCK finds it a hundred seconds on, and stalls two more before it answers: what the
	// wall clock leaves is anchored where it was read, so the stall is spent from it.
	var reads int

	clock := func() time.Time {
		reads++
		if reads == 4 {
			f.clock.advance(slept)
			time.Sleep(stall)
		}

		return f.clock.now()
	}

	if _, err := removeHomeOf(ctx, f.a, agrees{}, live, 9, 10, "operator ana", "", clock, f.sleepFor); err != nil ||
		homes.removed != 1 {
		t.Fatalf("the run: %v, %d asks; want it done", err, homes.removed)
	}

	if want := removalStepBound - slept - stall + time.Second/2; homes.left <= 0 || homes.left > want {
		t.Errorf("the cluster was asked with %v left after the host slept %v and stalled %v; want at most %v",
			homes.left, slept, stall, want)
	}

	// AND THE PROOF'S READ OF THE PLACE WITHIN THE SAME, SHORTER DEADLINE, never the step's.
	if len(lefts) == 0 || lefts[len(lefts)-1] <= 0 || lefts[len(lefts)-1] > homes.left {
		t.Errorf("the place was read after the removal with %v left (reads %v); want at most the %v the removal had",
			lefts, lefts, homes.left)
	}
}

// deadlineLedger is a ledger that records the deadline a run's delete was claimed under.
type deadlineLedger struct {
	*alloc.Allocator
	deadline *time.Time
	left     *time.Duration
}

func (l deadlineLedger) ClaimCephFSHomeRemovalDeleting(ctx context.Context, id, target, run string, until time.Time) error {
	*l.deadline, _ = ctx.Deadline()
	*l.left = time.Until(*l.deadline)

	return l.Allocator.ClaimCephFSHomeRemovalDeleting(ctx, id, target, run, until)
}

// A RUN'S DEADLINE IS TAKEN BEFORE ITS DELETE'S CLAIM (#2274): the delete is claimed under a deadline, and the
// cluster is asked under one no later.
func TestARunsDeadlineIsTakenBeforeItsDeletesClaim(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	homes := &heldRemover{}

	var (
		claimed time.Time
		left    time.Duration
	)

	if _, err := removeHomeOf(ctx, deadlineLedger{f.a, &claimed, &left}, agrees{}, homes, 9, 10, "operator ana", "",
		f.clock.now, f.sleepFor); err != nil || homes.removed != 1 {
		t.Fatalf("the run: %v, %d asks; want it done", err, homes.removed)
	}

	if left <= 0 || left > removalStepBound {
		t.Errorf("the delete was claimed with %v left on its deadline; want at most %v", left, removalStepBound)
	}

	if claimed.IsZero() || homes.deadline.IsZero() || homes.deadline.After(claimed) {
		t.Errorf("the delete was claimed under deadline %v and the cluster asked under %v; want a deadline at the "+
			"claim and the ask's no later", claimed, homes.deadline)
	}
}

// A RUN ASKS THE CLUSTER ONLY WHILE THE LEDGER STILL SAYS THE REMOVAL IS ITS OWN (#2274): another run finished
// the removal while this one was between its delete's claim and its ask, as no clock here could tell, and this
// one, reading the ledger again just before it asks, asks nothing.
func TestARunAsksOnlyWhileTheLedgerStillSaysTheRemovalIsItsOwn(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	homes := &heldRemover{}

	// THE OTHER RUN'S FINISH, written as the ledger writes one, at this run's third read of the clock (the one
	// its time left is taken from), after its delete was claimed.
	var reads int

	clock := func() time.Time {
		reads++
		if reads == 3 {
			finished := f.clock.now().UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
			if err := f.db.Tx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE home_removals SET state = 'removed', run = 'other',
					finished_at = $1 WHERE org_id = 9 AND user_id = 10 AND state = 'removing'`, finished)

				return err
			}); err != nil {
				t.Errorf("the other run's finish: %v", err)
			}
		}

		return f.clock.now()
	}

	got, err := removeHomeOf(ctx, f.a, agrees{}, homes, 9, 10, "operator ana", "", clock, f.sleepFor)
	if !errors.Is(err, alloc.ErrHomeRemovalRefused) || homes.removed != 0 || !got.Removed {
		t.Fatalf("a run whose removal another finished before it asked: %+v, %v, %d asks; want it refused, nothing "+
			"asked, the removal read back done", got, err, homes.removed)
	}
}

// A KEY FOUND FORGOTTEN WHILE A REMOVAL RUNS REFUSES IT JUST BEFORE ITS `rm` (#1279): recorded owed between its two
// readies, as the controller's sweep records one, it may be off the cluster's list with its sessions still there, so
// the home is left, and a run after it is revoked removes it.
func TestAKeyFoundForgottenSinceItsAdmissionRefusesARemoval(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	homes := &twiceReadyRemover{heldRemover: &heldRemover{}}
	homes.between = func() {
		if _, err := f.a.RecordForgottenHomeKeys(ctx, cephPlace, alloc.HomeOwner{Org: 9, User: 10},
			[]alloc.HomeKey{keyOf(lostCompute)}); err != nil {
			t.Errorf("record the forgotten key: %v", err)
		}
	}

	got, err := removeHomeOf(ctx, f.a, agrees{}, homes, 9, 10, "operator ana", "", f.clock.now, f.sleepFor)
	if !errors.Is(err, alloc.ErrHomeRemovalRefused) || homes.second == nil ||
		!strings.Contains(homes.second.Error(), "still owed their revocation") || homes.removed != 0 || got.Removed {
		t.Fatalf("a removal with a key found since: %+v, %v, the second ready %v, %d removed; want it refused there",
			got, err, homes.second, homes.removed)
	}

	if err := f.a.MarkComputeHomeRevoked(ctx, lostCompute, cephPlace); err != nil {
		t.Fatal(err)
	}

	// PAST THE REFUSED RUN'S WINDOW, which the next one waits for.
	f.clock.advance(time.Hour)

	homes.between = func() {}

	if got, err := removeHomeOf(ctx, f.a, agrees{}, homes, 9, 10, "operator ana", "", f.clock.now, f.sleepFor); err != nil ||
		homes.removed != 1 || !got.Removed {
		t.Fatalf("the removal run again once the key was revoked: %+v, %v, %d asks; want it done", got, err,
			homes.removed)
	}
}

// A RUN ASKS ONLY UNDER ITS OWN RUN AND ITS OWN WINDOW (#2274): right after its delete was claimed, the ledger
// comes to name another run, or a window shorter than this run recorded, the removal still open and deleting;
// either way this run, reading the ledger again just before it asks, asks nothing and leaves the record as it is.
func TestARunAsksOnlyUnderItsOwnRunAndWindow(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]string{
		"another run": `UPDATE home_removals SET run = 'other', detail = 'a staged word'
			WHERE org_id = 9 AND user_id = 10`,
		"a shorter window": `UPDATE home_removals SET attempted_until = $1, detail = 'a staged word'
			WHERE org_id = 9 AND user_id = 10`,
		"another owner": `UPDATE home_removals SET user_id = 11, detail = 'a staged word'
			WHERE org_id = 9 AND user_id = 10`,
		"another place": `UPDATE home_removals SET place = 'cephfs other homes/billet', detail = 'a staged word'
			WHERE org_id = 9 AND user_id = 10`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newRunFixture(t)
			ctx := t.Context()
			homes := &heldRemover{}

			var (
				reads  int
				staged alloc.HomeRemoval
			)

			clock := func() time.Time {
				reads++
				if reads == 3 {
					open, _, err := f.a.OpenHomeRemoval(ctx, 9, 10)
					if err != nil {
						t.Errorf("reading the removal to stage: %v", err)
					}

					shorter := f.clock.now().Add(time.Minute).UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
					if err := f.db.Tx(ctx, func(tx *sql.Tx) error {
						args := []any{}
						if strings.Contains(set, "$1") {
							args = append(args, shorter)
						}

						_, err := tx.ExecContext(ctx, set, args...)

						return err
					}); err != nil {
						t.Errorf("staging %s: %v", name, err)
					}

					if staged, _, err = f.a.HomeRemoval(ctx, open.ID); err != nil {
						t.Errorf("reading the staged removal: %v", err)
					}
				}

				return f.clock.now()
			}

			got, err := removeHomeOf(ctx, f.a, agrees{}, homes, 9, 10, "operator ana", "", clock, f.sleepFor)
			if !errors.Is(err, alloc.ErrHomeRemovalRefused) || homes.removed != 0 || !got.Open {
				t.Fatalf("a run whose removal came to name %s: %+v, %v, %d asks; want it refused, nothing asked",
					name, got, err, homes.removed)
			}

			if got != staged || staged.Detail != "a staged word" {
				t.Errorf("the removal reads %+v; want it as staged, %+v, nothing written over it", got, staged)
			}
		})
	}
}

// A TAKEOVER WHOSE PLACE MOVED WHILE IT WAITED ASKS NOTHING (#2274): the cluster reached once the wait is over is
// not the one the removal was admitted at, so nothing is asked of it.
func TestATakeoverWhosePlaceMovedWhileItWaitedAsksNothing(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	f.stagedDeleting(t)
	homes := &heldRemover{}

	sleep := func(ctx context.Context, d time.Duration) error {
		homes.mu.Lock()
		homes.where = "cephfs elsewhere homes/billet"
		homes.mu.Unlock()

		return f.sleepFor(ctx, d)
	}

	got, err := removeHomeOf(ctx, f.a, agrees{}, homes, 9, 10, "operator ana", "", f.clock.now, sleep)
	if err == nil || homes.removed != 0 || !got.Open {
		t.Fatalf("a takeover whose place moved while it waited: %+v, %v, %d asks; want it refused, nothing asked",
			got, err, homes.removed)
	}
}

// orderLedger is a ledger that writes a run's delete claim into a shared log, and moves its cluster as it does
// when moveTo is set.
type orderLedger struct {
	*alloc.Allocator
	log    *[]string
	homes  *heldRemover
	moveTo string
}

func (l orderLedger) ClaimCephFSHomeRemovalDeleting(ctx context.Context, id, target, run string, until time.Time) error {
	err := l.Allocator.ClaimCephFSHomeRemovalDeleting(ctx, id, target, run, until)

	l.homes.mu.Lock()
	*l.log = append(*l.log, "deleting")

	if l.moveTo != "" {
		l.homes.where = l.moveTo
	}
	l.homes.mu.Unlock()

	return err
}

// loggingRemover is a held remover that writes each ask into a shared log.
type loggingRemover struct {
	*heldRemover
	log *[]string
}

func (r loggingRemover) Where(ctx context.Context) (string, error) {
	r.mu.Lock()
	*r.log = append(*r.log, "where")
	r.mu.Unlock()

	return r.heldRemover.Where(ctx)
}

func (r loggingRemover) Remove(ctx context.Context, owner agentauth.Owner, admitted ceph.HomeState, removal string,
	ready func(context.Context) (context.Context, context.CancelFunc, error),
) error {
	r.mu.Lock()
	*r.log = append(*r.log, "remove")
	r.mu.Unlock()

	return r.heldRemover.Remove(ctx, owner, admitted, removal, ready)
}

// A RUN CHECKS ITS PLACE AFTER ITS DELETE'S CLAIM (#2274): the cluster's place is read again under the ask's own
// deadline once the delete is claimed and before the cluster is asked, so a cluster that moved while the delete
// was being claimed is asked nothing; one that did not is asked once, the proof's read after it.
func TestARunChecksItsPlaceAfterItsDeletesClaim(t *testing.T) {
	t.Parallel()

	for name, moveTo := range map[string]string{"stays": "", "moves": "cephfs elsewhere homes/billet"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newRunFixture(t)
			ctx := t.Context()

			var log []string

			held := &heldRemover{}
			homes := loggingRemover{held, &log}

			got, err := removeHomeOf(ctx, orderLedger{f.a, &log, held, moveTo}, agrees{}, homes, 9, 10, "operator ana", "",
				f.clock.now, f.sleepFor)

			if moveTo != "" {
				if err == nil || held.removed != 0 || !got.Open {
					t.Fatalf("a run whose cluster moved during its delete's claim: %+v, %v, %d asks; want it refused, "+
						"nothing asked", got, err, held.removed)
				}

				return
			}

			if err != nil || held.removed != 1 {
				t.Fatalf("the run: %v, %d asks; want it done", err, held.removed)
			}

			if want := []string{"where", "deleting", "where", "remove", "where"}; !slices.Equal(log, want) {
				t.Errorf("the run asked %v; want %v: its place read after its delete's claim, before the ask", log,
					want)
			}
		})
	}
}

// liveRemover is a held remover that answers where it is reached only under a live context, as a cluster's client
// does, and records how long each read had left, none for a read with no deadline.
type liveRemover struct {
	*heldRemover
	lefts *[]time.Duration
}

func (r liveRemover) Where(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	left := time.Duration(-1)
	if d, ok := ctx.Deadline(); ok {
		left = time.Until(d)
	}

	r.mu.Lock()
	*r.lefts = append(*r.lefts, left)
	r.mu.Unlock()

	return r.heldRemover.Where(ctx)
}

// A TAKEOVER READS ITS PLACE UNDER A LIVE DEADLINE (#2274): its two-minute wait passes on the bubble's clock, as it
// does on a host's, every deadline the run took before the wait passing with it, and the place it reads after the
// wait is read under a deadline of its own, so the takeover is carried out.
func TestATakeoverReadsItsPlaceUnderALiveDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRunFixture(t)
		ctx := t.Context()
		f.stagedDeleting(t)

		var lefts []time.Duration

		homes := liveRemover{&heldRemover{}, &lefts}

		sleep := func(ctx context.Context, d time.Duration) error {
			time.Sleep(d)
			f.clock.advance(d)

			return ctx.Err()
		}

		got, err := removeHomeOf(ctx, f.a, agrees{}, homes, 9, 10, "operator ana", "", f.clock.now, sleep)
		if err != nil || !got.Removed || homes.removed != 1 {
			t.Fatalf("a takeover after its wait: %+v, %v, %d asks; want it done", got, err, homes.removed)
		}

		// THE ADMISSION'S READ, THEN THE TWO AFTER THE WAIT: each of those under a deadline of the run's step, at
		// most its bound off.
		if len(lefts) != 3 {
			t.Fatalf("the place was read %d times (%v); want three", len(lefts), lefts)
		}

		for _, left := range lefts[1:] {
			if left <= 0 || left > removalStepBound {
				t.Errorf("a read after the wait had %v left; want a deadline of its own, at most %v", left,
					removalStepBound)
			}
		}
	})
}

// incarnationCluster is a cluster holding one incarnation of the owner's home, or none, which answers a removal as
// ceph.Homes does (#2278): asked of another incarnation, or bound to none while a home is there, it refuses and
// removes nothing.
type incarnationCluster struct {
	mu sync.Mutex
	// home is the incarnation there, "" none; reads, while any are left, are what Incarnation answers instead,
	// one a call.
	home    string
	reads   []string
	removed []string
	// owners are the owners Incarnation was asked of; readErr, when set, is its answer.
	owners  []agentauth.Owner
	readErr error
	// between, when set, runs once the incarnation is read and matched and before ready is asked: what a host
	// that slept with the cluster's answer in hand would find when it woke. fail, when set, is every Remove's answer,
	// nothing read or removed.
	between func()
	fail    error
}

func (*incarnationCluster) RemovalAvailable(context.Context) error { return nil }

func (*incarnationCluster) Namespace(agentauth.Owner) string { return testHomeNamespace }

func (*incarnationCluster) Where(context.Context) (string, error) {
	return "cephfs fsid homes/billet", nil
}

func (c *incarnationCluster) State(_ context.Context, owner agentauth.Owner) (ceph.HomeState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.owners = append(c.owners, owner)
	if c.readErr != nil {
		return ceph.HomeState{}, c.readErr
	}

	if len(c.reads) > 0 {
		read := c.reads[0]
		c.reads = c.reads[1:]

		return ceph.HomeState{Incarnation: read}, nil
	}

	return ceph.HomeState{Incarnation: c.home}, nil
}

// Remove reads the home, matches it and asks ready as ceph.Homes does, then removes WHATEVER HOME IS THERE WHEN IT
// IS SENT, as a name-only `rm` does: the read and the removal are two commands, never one.
func (c *incarnationCluster) Remove(ctx context.Context, owner agentauth.Owner, admitted ceph.HomeState, _ string,
	ready func(context.Context) (context.Context, context.CancelFunc, error),
) error {
	incarnation := admitted.Incarnation

	c.mu.Lock()
	c.owners = append(c.owners, owner)
	found := c.home
	between := c.between
	c.between = nil
	fail := c.fail
	c.mu.Unlock()

	if fail != nil {
		return fail
	}

	switch {
	case found == "":
		// ITS ABSENCE ANSWERED ON READY'S WORD, as ceph.Homes answers it.
		_, done, err := ready(ctx)
		if err != nil {
			return err
		}

		done()

		return nil
	case incarnation == "":
		return fmt.Errorf("%w: a home is there", ceph.ErrRemovalUnbound)
	case incarnation != found:
		return fmt.Errorf("%w: the home is %s", ceph.ErrHomeGivenSince, found)
	}

	if between != nil {
		between()
	}

	_, done, err := ready(ctx)
	if err != nil {
		return err
	}
	defer done()

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.home != "" {
		c.removed = append(c.removed, c.home)
		c.home = ""
	}

	return nil
}

// The incarnations of owner 9/10's home a test gives them.
const (
	homeFirst = "630acf60-1373-4b66-97ea-36306f84bb09"
	homeSince = "0f7c3d1e-8a2b-4c5d-9e6f-a1b2c3d4e5f6"
)

// snapshot is what a backup holds of removal id now: its row and its trail; restore puts the ledger back to it,
// the row as it was and the trail without anything recorded since.
func (f *runFixture) snapshot(t *testing.T, id string) (restore func()) {
	t.Helper()

	ctx := t.Context()

	var (
		rowState, detail, finished, phase, run, until, target string
		seq                                                   int64
	)

	if err := f.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT state, detail, finished_at, phase, run, attempted_until, target
			FROM home_removals WHERE id = $1`, id).Scan(&rowState, &detail, &finished, &phase, &run, &until,
			&target); err != nil {
			return err
		}

		return tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM home_removal_events`).Scan(&seq)
	}); err != nil {
		t.Fatal(err)
	}

	return func() {
		t.Helper()

		if err := f.db.Tx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE home_removals SET state = $1, detail = $2, finished_at = $3,
				phase = $4, run = $5, attempted_until = $6, target = $7 WHERE id = $8`, rowState, detail, finished,
				phase, run, until, target, id); err != nil {
				return err
			}

			_, err := tx.ExecContext(ctx, `DELETE FROM home_removal_events WHERE seq > $1`, seq)

			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// A RESTORED REMOVAL REMOVES NO HOME GIVEN SINCE (#2278): a CephFS removal is bound at its admission to the
// incarnation of the home there. A backup taken once it was admitted, or once a run had left it deleting, holds it
// open; carried out since, the owner given a new home under the same name, and the backup restored, its resume
// removes nothing, and its refusal says to abandon it. A removal admitted bound to no incarnation, as one admitted
// before incarnations were recorded, is resumed against a home there no more than one bound to another.
func TestARestoredCephFSRemovalRemovesNoHomeGivenSince(t *testing.T) {
	t.Parallel()

	for _, backup := range []string{"admitted", "deleting", "bound to none"} {
		f := newRunFixture(t)
		ctx := t.Context()
		cluster := &incarnationCluster{home: homeFirst}

		bound := homeFirst
		if backup == "bound to none" {
			bound = ""
		}

		r, err := f.a.BeginHomeRemoval(ctx, 9, 10, config.HomesCephFS, "cephfs fsid homes/billet", bound,
			"operator ana")
		if err != nil {
			t.Fatal(err)
		}

		if backup == "deleting" {
			// A RUN THAT LEFT IT DELETING: its delete claimed, the cluster's answer lost.
			cluster.fail = errors.New("signal: killed")

			if _, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator ana", r.ID, f.clock.now,
				f.sleepFor); err == nil {
				t.Fatal("the run whose ask failed answered nil")
			}

			cluster.fail = nil

			if got, _, err := f.a.HomeRemoval(ctx, r.ID); err != nil || got.Phase != alloc.HomeRemovalDeleting {
				t.Fatalf("the run that failed left %+v, %v; want it deleting", got, err)
			}
		}

		restore := f.snapshot(t, r.ID)

		f.past()

		if backup == "bound to none" {
			// A REMOVAL BOUND TO NONE IS CLOSED ONLY ON ITS HOME'S ABSENCE, proved here once the home is gone.
			cluster.home = ""

			done, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator ana", r.ID, f.clock.now, f.sleepFor)
			if err != nil || !done.Removed || len(cluster.removed) != 0 {
				t.Fatalf("%s: the removal of a home absent: %+v, %v, removed %v; want it done, nothing removed",
					backup, done, err, cluster.removed)
			}
		} else {
			done, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator ana", r.ID, f.clock.now, f.sleepFor)
			if err != nil || !done.Removed || !slices.Equal(cluster.removed, []string{homeFirst}) {
				t.Fatalf("%s: the removal: %+v, %v, removed %v; want it carried out", backup, done, err,
					cluster.removed)
			}
		}

		// A HOME GIVEN SINCE UNDER THE SAME NAME, AND THE BACKUP RESTORED: the removal open again, its trail holding
		// nothing after the backup.
		cluster.home = homeSince
		restore()
		f.past()

		if restored, _, err := f.a.HomeRemoval(ctx, r.ID); err != nil || !restored.Open || restored.Target != bound {
			t.Fatalf("%s: the restored removal reads %+v, %v; want it open, bound to %q", backup, restored, err, bound)
		}

		if events, err := f.a.HomeRemovalEvents(ctx, 9, 10, 10); err != nil || slices.ContainsFunc(events,
			func(e alloc.HomeRemovalEvent) bool { return e.Kind == alloc.HomeRemovalCarriedOut }) {
			t.Fatalf("%s: the restored trail reads %+v, %v; want nothing carried out in it", backup, events, err)
		}

		removed := len(cluster.removed)

		got, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator ana", r.ID, f.clock.now, f.sleepFor)
		if !errors.Is(err, alloc.ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "abandon") ||
			len(cluster.removed) != removed || cluster.home != homeSince {
			t.Fatalf("%s: the restored removal resumed against the home given since: %+v, %v, removed %v, home %q; "+
				"want it refused, saying to abandon it, the home given since kept", backup, got, err, cluster.removed,
				cluster.home)
		}

		restored, found, err := f.a.OpenHomeRemoval(ctx, 9, 10)
		if err != nil || !found || restored.ID != r.ID || restored.Target != bound {
			t.Fatalf("%s: the restored removal reads %+v, %t, %v; want it open as restored", backup, restored, found,
				err)
		}

		// AND A COMMAND NAMING NO REMOVAL, which goes on with the one open, refused the same way, the removal as
		// it was restored.
		if _, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator bob", "", f.clock.now,
			f.sleepFor); !errors.Is(err, alloc.ErrHomeRemovalRefused) || len(cluster.removed) != removed ||
			cluster.home != homeSince {
			t.Fatalf("%s: an unnamed command against the restored removal: %v, removed %v; want it refused, nothing "+
				"removed", backup, err, cluster.removed)
		}

		if after, _, err := f.a.HomeRemoval(ctx, r.ID); err != nil || after != restored {
			t.Fatalf("%s: after the unnamed command the removal reads %+v, %v; want it as restored, %+v", backup,
				after, err, restored)
		}
	}
}

// A RUN ASKS ONLY THE INCARNATION ITS REMOVAL IS BOUND TO (#2278): a home read absent when its resume was admitted,
// and there as another incarnation when the cluster is asked, is refused at the ask, nothing removed, the removal
// left open saying why; one bound to the home there is removed by that incarnation.
func TestARunAsksOnlyTheIncarnationItsRemovalIsBoundTo(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	cluster := &incarnationCluster{home: homeFirst}

	r, err := f.a.BeginHomeRemoval(ctx, 9, 10, config.HomesCephFS, "cephfs fsid homes/billet", homeFirst,
		"operator ana")
	if err != nil {
		t.Fatal(err)
	}

	// READ AS ITS OWN INCARNATION WHEN THE RUN BEGAN, ANOTHER AT ITS ASK: refused at the ask, saying to abandon.
	cluster.home, cluster.reads = homeSince, []string{homeFirst}

	got, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator ana", r.ID, f.clock.now, f.sleepFor)
	if !errors.Is(err, ceph.ErrHomeGivenSince) || !strings.Contains(err.Error(), "abandon") ||
		len(cluster.removed) != 0 || cluster.home != homeSince || !got.Open || got.Removed {
		t.Fatalf("a run whose home is another incarnation at its ask: %+v, %v, removed %v; want it refused at the "+
			"ask, nothing removed, the removal open", got, err, cluster.removed)
	}

	if open, _, err := f.a.OpenHomeRemoval(ctx, 9, 10); err != nil || !strings.Contains(open.Detail,
		"another incarnation") {
		t.Fatalf("the removal refused at its ask reads %+v, %v; want it saying why", open, err)
	}

	// READ ABSENT WHEN THE RUN BEGAN, A HOME THERE AT ITS ASK: the run proves absence alone and removes nothing,
	// whatever its removal is bound to, saying to read it afresh by its id.
	cluster.home, cluster.reads = homeFirst, []string{""}
	f.past()

	got, err = removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator ana", r.ID, f.clock.now, f.sleepFor)
	if !errors.Is(err, ErrHomeAppeared) || errors.Is(err, ceph.ErrRemovalUnbound) ||
		!strings.Contains(err.Error(), "--removal "+r.ID) ||
		len(cluster.removed) != 0 || cluster.home != homeFirst || !got.Open || got.Removed {
		t.Fatalf("a run that read the home absent, a home there at its ask: %+v, %v, removed %v; want it refused, "+
			"nothing removed, the removal open", got, err, cluster.removed)
	}

	// THE INCARNATION IT IS BOUND TO, ASKED OF THAT ONE.
	cluster.home = homeFirst
	f.past()

	if got, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator ana", r.ID, f.clock.now, f.sleepFor); err != nil ||
		!got.Removed || !slices.Equal(cluster.removed, []string{homeFirst}) {
		t.Fatalf("a run of its own incarnation: %+v, %v, removed %v; want it carried out", got, err, cluster.removed)
	}
}

// AN OWNER'S CEPHFS REQUEST IS BOUND TO THE INCARNATION THE CLUSTER ANSWERS (#2278), read where it is admitted:
// the removal it opens names that incarnation, and an incarnation that could not be read opens none, answered as
// could-not-tell.
func TestAnOwnersCephFSRequestIsBoundToTheIncarnationTheClusterAnswers(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()

	if _, err := f.a.EFSHomeUID(ctx, 9, 10, alloc.EFSUIDRequest{Range: config.UIDRange{First: 1000000000,
		Last: 1000000010}}); err != nil {
		t.Fatal(err)
	}

	// THE OWNER'S OWN HOME, read by their ids through the edge's own lookup, beside a home of the owner their ids
	// swapped would name.
	reader := &ownerHomeReader{place: "cephfs fsid homes/billet", homes: map[agentauth.Owner]string{
		{Org: 9, User: 10}: homeFirst, {Org: 10, User: 9}: homeSince}}

	// THE PRODUCTION RESOLVER, its cluster's client the reader.
	edge := &edgeWorkspaces{a: f.a, now: f.clock.now, homeTarget: ownerTargetWith(t, cephFSHomesConfig(t.TempDir()),
		func() (cephFSHomeReader, error) { return reader, nil })}
	owner := api.WorkspaceOwner{Login: "octocat", ID: 10}

	reader.err = errors.New("signal: killed")
	if _, err := edge.RequestHomeRemoval(ctx, owner, 9); !isRefusal(err, http.StatusServiceUnavailable) {
		t.Fatalf("a request whose home could not be read: %v; want 503", err)
	}

	if _, open, err := f.a.OpenHomeRemoval(ctx, 9, 10); err != nil || open {
		t.Fatalf("a request whose home could not be read opened a removal (%t, %v)", open, err)
	}

	reader.err, reader.asked = nil, nil

	got, err := edge.RequestHomeRemoval(ctx, owner, 9)
	if err != nil || got.State != apiwire.HomeRemovalOpen {
		t.Fatalf("the owner's request: %+v, %v; want it open", got, err)
	}

	if r := removalOf(t, f.a, 10, got.ID); r.Target != homeFirst || r.Backend != config.HomesCephFS ||
		!slices.Equal(reader.asked, []agentauth.Owner{{Org: 9, User: 10}}) {
		t.Fatalf("the owner's removal reads %+v, the cluster asked of %v; want it bound to %s, their own home's",
			r, reader.asked, homeFirst)
	}
}

// A RUN THAT SLEPT WITH THE CLUSTER'S ANSWER IN HAND REMOVES NOTHING (#2278): its run read its home as the
// incarnation it was admitted for, then its host slept. Meanwhile its window passed, another run took the removal
// over and carried it out, and a start gave the owner a new home under the same name: woken, the run is refused
// before its removal is sent, and the new home is kept. Each of the two things that lapse refuses it alone: the
// removal no longer its own, with time left on the wall clock; and the wall clock's time gone, the removal still its
// own.
func TestARunThatSleptWithTheClustersAnswerRemovesNothing(t *testing.T) {
	t.Parallel()

	for what, slept := range map[string]func(t *testing.T, f *runFixture, cluster *incarnationCluster, id string){
		"taken over and carried out": func(t *testing.T, f *runFixture, cluster *incarnationCluster, id string) {
			t.Helper()

			ctx := t.Context()
			f.past()

			done, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator bob", id, f.clock.now, f.sleepFor)
			if err != nil || !done.Removed || !slices.Equal(cluster.removed, []string{homeFirst}) {
				t.Errorf("the run that took it over: %+v, %v, removed %v; want it carried out", done, err,
					cluster.removed)
			}

			events, err := f.a.HomeRemovalEvents(ctx, 9, 10, 1)
			if err != nil || len(events) != 1 || events[0].Kind != alloc.HomeRemovalCarriedOut {
				t.Errorf("the trail's last move: %+v, %v; want it carried out", events, err)
			}

			// A START GIVES THE OWNER A NEW HOME, which nothing holds back once the removal is done.
			cluster.mu.Lock()
			cluster.home = homeSince
			cluster.mu.Unlock()
		},
		"no longer its own, with time left": func(t *testing.T, f *runFixture, _ *incarnationCluster, id string) {
			t.Helper()

			ctx := t.Context()

			if err := f.db.Tx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE home_removals SET run = 'other' WHERE id = $1`, id)

				return err
			}); err != nil {
				t.Error(err)
			}
		},
		"its own, the wall clock's time gone": func(_ *testing.T, f *runFixture, _ *incarnationCluster, _ string) {
			f.clock.advance(2 * removalStepFence)
		},
	} {
		f := newRunFixture(t)
		ctx := t.Context()
		cluster := &incarnationCluster{home: homeFirst}

		r, err := f.a.BeginHomeRemoval(ctx, 9, 10, config.HomesCephFS, "cephfs fsid homes/billet", homeFirst,
			"operator ana")
		if err != nil {
			t.Fatal(err)
		}

		cluster.between = func() { slept(t, f, cluster, r.ID) }
		before := len(cluster.removed)

		_, err = removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator ana", r.ID, f.clock.now, f.sleepFor)

		cluster.mu.Lock()
		removedNow, home := len(cluster.removed), cluster.home
		cluster.mu.Unlock()

		if what == "taken over and carried out" {
			before = 1
		}

		if err == nil || removedNow != before || (what == "taken over and carried out") != (home == homeSince) ||
			(what != "taken over and carried out" && home != homeFirst) {
			t.Errorf("%s: the run woken: %v, removed %d (want %d), home %q; want it refused, removing nothing more",
				what, err, removedNow, before, home)
		}
	}
}

// ownerHomeReader is a cluster an owner's request reads: the place, and the incarnation of each owner's home.
type ownerHomeReader struct {
	place    string
	homes    map[agentauth.Owner]string
	err      error
	asked    []agentauth.Owner
	whereErr error
}

func (r *ownerHomeReader) Where(context.Context) (string, error) { return r.place, r.whereErr }

func (r *ownerHomeReader) State(_ context.Context, owner agentauth.Owner) (ceph.HomeState, error) {
	r.asked = append(r.asked, owner)

	return ceph.HomeState{Incarnation: r.homes[owner]}, r.err
}

// AN OWNER'S CEPHFS REQUEST READS THEIR OWN HOME'S INCARNATION (#2278): the owner asking, never another, the
// place and the incarnation answered as the cluster answers them, none for a home absent, and a read that failed
// answered as could-not-tell, never an incarnation.
func TestAnOwnersCephFSRequestReadsTheirOwnHomesIncarnation(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	owner, other := agentauth.Owner{Org: 9, User: 10}, agentauth.Owner{Org: 9, User: 11}
	reader := &ownerHomeReader{place: "cephfs fsid homes/billet",
		homes: map[agentauth.Owner]string{owner: homeFirst, other: homeSince}}

	place, home, err := cephFSOwnerTarget(ctx, reader, owner)
	incarnation := home.Incarnation
	if err != nil || place != reader.place || incarnation != homeFirst ||
		!slices.Equal(reader.asked, []agentauth.Owner{owner}) {
		t.Fatalf("an owner's target: %q %q %v, asked %v; want their own home's incarnation %s", place, incarnation,
			err, reader.asked, homeFirst)
	}

	if _, home, err := cephFSOwnerTarget(ctx, &ownerHomeReader{place: reader.place}, owner); err != nil ||
		home.Incarnation != "" {
		t.Fatalf("an owner whose home is absent: %q, %v; want none", home.Incarnation, err)
	}

	for what, r := range map[string]*ownerHomeReader{
		"its incarnation unread": {place: reader.place, homes: reader.homes, err: errors.New("signal: killed")},
		"its place unread":       {homes: reader.homes, whereErr: errors.New("signal: killed")},
	} {
		if _, home, err := cephFSOwnerTarget(ctx, r, owner); err == nil || home != (ceph.HomeState{}) {
			t.Errorf("%s: %+v, %v; want could-not-tell and no home", what, home, err)
		}
	}
}

// AN OWNER'S REQUEST FOR AN INCARNATION A REMOVAL CARRIED OUT IS COULD-NOT-TELL (#2278): the home was read before
// that removal, so what is there now is unknown; the person is asked to ask again, never told they have no home.
func TestAnOwnersRequestOfARemovedIncarnationIsCouldNotTell(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()

	if _, err := f.a.EFSHomeUID(ctx, 9, 10, alloc.EFSUIDRequest{Range: config.UIDRange{First: 1000000000,
		Last: 1000000010}}); err != nil {
		t.Fatal(err)
	}

	cluster := &incarnationCluster{home: homeFirst}
	if done, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator ana", "", f.clock.now, f.sleepFor); err != nil ||
		!done.Removed {
		t.Fatalf("the operator's removal: %+v, %v", done, err)
	}

	edge := &edgeWorkspaces{a: f.a, now: f.clock.now,
		homeTarget: func(context.Context, agentauth.Owner) (ownerHome, error) {
			return ownerHome{backend: config.HomesCephFS, place: "cephfs fsid homes/billet",
				ceph: ceph.HomeState{Incarnation: homeFirst}}, nil
		}}

	_, err := edge.RequestHomeRemoval(ctx, api.WorkspaceOwner{Login: "octocat", ID: 10}, 9)
	if !isRefusal(err, http.StatusServiceUnavailable) {
		t.Fatalf("a request for a removed incarnation: %v; want 503, never a claim the owner has no home", err)
	}

	if _, open, err := f.a.OpenHomeRemoval(ctx, 9, 10); err != nil || open {
		t.Fatalf("a stale request opened a removal (%t, %v)", open, err)
	}
}

// readylessRemover is a held remover whose removal answers without asking ready, as no cluster client of billet's
// does.
type readylessRemover struct{ *heldRemover }

func (readylessRemover) Remove(context.Context, agentauth.Owner, ceph.HomeState, string,
	func(context.Context) (context.Context, context.CancelFunc, error),
) error {
	return nil
}

// A REMOVAL ANSWERED WITHOUT READY'S WORD PROVES NOTHING (#2278): a client that answered without asking whether the
// run still held its removal says nothing the run may record, and the removal is left open.
func TestARemovalAnsweredWithoutReadyProvesNothing(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()

	got, err := removeHomeOf(ctx, f.a, agrees{}, readylessRemover{&heldRemover{}}, 9, 10, "operator ana", "", f.clock.now,
		f.sleepFor)
	if err == nil || !strings.Contains(err.Error(), "without asking whether the run still held it") ||
		!got.Open || got.Removed {
		t.Fatalf("a removal answered without ready: %+v, %v; want it refused, the removal open", got, err)
	}
}

// lostAdmissionLedger is a removal ledger whose admission's commit does not answer: it returns the removal it
// would have recorded beside an error, as alloc.BeginCephFSHomeRemoval does when its commit fails.
type lostAdmissionLedger struct{ *removalLedgerFake }

func (l lostAdmissionLedger) BeginCephFSHomeRemoval(ctx context.Context, org, user int64, place, incarnation string,
	guard alloc.HomeGuard, by string,
) (alloc.HomeRemoval, error) {
	r, err := l.removalLedgerFake.BeginCephFSHomeRemoval(ctx, org, user, place, incarnation, guard, by)
	if err != nil {
		return r, err
	}

	return r, errors.New("the commit's answer was lost")
}

// A CEPHFS ADMISSION WHOSE COMMIT DID NOT ANSWER KEEPS ITS REMOVAL'S ID (#2278): whether it was recorded could not
// be read, and its id, which is what goes on with it by name, is answered with that; nothing is asked.
func TestALostCephFSAdmissionKeepsItsRemovalsID(t *testing.T) {
	t.Parallel()

	a := &removalLedgerFake{}
	homes := &removerFake{}

	got, err := removeHomeOf(t.Context(), lostAdmissionLedger{a}, agrees{}, homes, 9, 10, "operator ana", "", time.Now,
		noSleep)
	if !errors.Is(err, ErrRemovalUnread) || got.ID != "r1" || slices.Contains(homes.calls, "remove org 9 user 10") {
		t.Fatalf("a lost admission: %+v, %v, the cluster asked %v; want its id with could-not-tell, nothing asked",
			got, err, homes.calls)
	}
}

// A RESTORED REMOVAL WHOSE HOME IS GONE FINISHES ON ITS ABSENCE, BOUND AS IT WAS (#2278): a run left it deleting
// bound to its home's incarnation, another carried it out, and a ledger restored from the backup taken between
// brings it back open; resumed by its id with the home still gone, it is recorded done under its own binding, its
// restored trail carrying it out once, and the cluster is asked to remove nothing more.
func TestARestoredBoundRemovalFinishesOnItsHomesAbsence(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	cluster := &incarnationCluster{home: homeFirst}

	r, err := f.a.BeginHomeRemoval(ctx, 9, 10, config.HomesCephFS, "cephfs fsid homes/billet", homeFirst,
		"operator ana")
	if err != nil {
		t.Fatal(err)
	}

	cluster.fail = errors.New("signal: killed")
	if _, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator ana", r.ID, f.clock.now, f.sleepFor); err == nil {
		t.Fatal("the run whose ask failed answered nil")
	}

	cluster.fail = nil

	// LEFT DELETING by the run whose ask failed, bound to its incarnation: what the backup holds.
	left, _, err := f.a.HomeRemoval(ctx, r.ID)
	if err != nil || !left.Open || left.Phase != alloc.HomeRemovalDeleting || left.Run == "" ||
		left.AttemptedUntil == "" || left.Target != homeFirst {
		t.Fatalf("the failed run left %+v, %v; want it open, deleting, held by its run, bound to %s", left, err,
			homeFirst)
	}

	restore := f.snapshot(t, r.ID)
	f.past()

	if done, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator ana", r.ID, f.clock.now, f.sleepFor); err != nil ||
		!done.Removed {
		t.Fatalf("the removal carried out: %+v, %v", done, err)
	}

	restore()
	f.past()

	if restored, _, err := f.a.HomeRemoval(ctx, r.ID); err != nil || restored != left {
		t.Fatalf("the restored removal reads %+v, %v; want it as the backup held it, %+v", restored, err, left)
	}

	// A TAKEOVER OF ONE LEFT DELETING WAITS A STEP FIRST.
	var waited []time.Duration

	sleep := func(ctx context.Context, d time.Duration) error {
		waited = append(waited, d)

		return f.sleepFor(ctx, d)
	}

	done, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator ana", r.ID, f.clock.now, sleep)
	if !slices.Equal(waited, []time.Duration{removalStepFence}) {
		t.Fatalf("the takeover waited %v; want one step, %v", waited, removalStepFence)
	}

	if err != nil || !done.Removed || done.Target != homeFirst || !slices.Equal(cluster.removed, []string{homeFirst}) {
		t.Fatalf("the restored removal of a home gone: %+v, %v, removed %v; want it done under %s, nothing more "+
			"removed", done, err, cluster.removed, homeFirst)
	}

	// EVERY READ AND EVERY REMOVAL ASKED OF OWNER 9/10'S HOME, the takeover's and the named resume's among them.
	for _, o := range cluster.owners {
		if o != (agentauth.Owner{Org: 9, User: 10}) {
			t.Fatalf("the cluster was asked of %v; want owner 9/10 alone", cluster.owners)
		}
	}

	events, err := f.a.HomeRemovalEvents(ctx, 9, 10, 10)
	if err != nil {
		t.Fatal(err)
	}

	carried := 0

	for _, e := range events {
		if e.Kind == alloc.HomeRemovalCarriedOut {
			carried++
		}
	}

	if carried != 1 {
		t.Fatalf("the restored trail carries the removal out %d times (%+v); want once", carried, events)
	}
}

// cephFSHomesConfig is a deployment keeping CephFS homes, its identity directory dir, whose ceph.conf and
// keyring are paths under dir that are never made, so nothing built from it reaches a cluster.
func cephFSHomesConfig(dir string) *config.Config {
	return &config.Config{Server: &config.ServerConfig{IdentityDir: dir, Workspaces: &config.WorkspacesConfig{
		Homes: &config.HomesConfig{Backend: config.HomesCephFS, CephFS: &config.CephFSHomesConfig{
			ConfPath: filepath.Join(dir, "absent-ceph.conf"), FS: "homes", Group: "billet",
			User: "billet-homes-homes-billet", KeyringPath: filepath.Join(dir, "absent.keyring"),
			Size: 100 * config.MiB}}}}}
}

// A CEPHFS HOME IS NEVER NAMED FROM AN IDENTITY MINTED TO ASK (#2278): a home's subvolume is named from the
// deployment's identity, so an identity directory holding none names no home of this deployment's; a removal is
// refused, and no identity is made.
func TestACephFSHomeIsNeverNamedFromAMintedIdentity(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := cephFSHomesConfig(dir)

	if _, err := RemoveHomeRemoval(t.Context(), cfg, nil, boundTo("0123456789abcdef0123456789abcdef"), 9, 10,
		"operator ana", ""); !errors.Is(err,
		ErrHomeRemovalUnavailable) || !strings.Contains(err.Error(), "no deployment identity") {
		t.Fatalf("a removal with no identity answered %v; want it refused for the identity", err)
	}

	if _, found, err := state.PeekDeploymentID(dir); err != nil || found {
		t.Fatalf("after it, the identity directory holds one (%t, %v); want none made", found, err)
	}
}

// boundTo is a ledger bound to deployment, "" for none; err, when set, is its read's.
type boundLedger struct {
	deployment string
	err        error
}

func boundTo(deployment string) boundLedger { return boundLedger{deployment: deployment} }

func (l boundLedger) DeploymentBinding(context.Context) (string, error) { return l.deployment, l.err }

// A HOME IS REMOVED ONLY FROM A LEDGER PROVED THIS DEPLOYMENT'S (#2278): a removal decides from the ledger that
// nothing holds the home, so a ledger bound to no deployment (one a wrong DSN reached, which an operator's open
// takes), to another, or whose binding could not be read refuses it before the cluster or the file system is
// asked anything, on either backend.
func TestAHomeIsRemovedOnlyFromALedgerProvedThisDeployments(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	deployment, err := state.DeploymentID(dir)
	if err != nil {
		t.Fatal(err)
	}

	efs := cephFSHomesConfig(dir)
	efs.Server.Workspaces.Homes = &config.HomesConfig{Backend: config.HomesEFS, EFS: &config.EFSHomesConfig{
		Region: "us-west-2", FileSystemID: "fs-0123456789abcdef0"}}

	for name, c := range map[string]struct {
		ledger LedgerBinding
		says   string
	}{
		"none opened":        {nil, "no ledger was opened"},
		"bound to none":      {boundTo(""), "bound to no deployment"},
		"bound to another":   {boundTo("fedcba9876543210fedcba9876543210"), "bound to deployment fedcba98"},
		"its binding unread": {boundLedger{err: errors.New("connection refused")}, "could not be read"},
	} {
		for _, cfg := range []*config.Config{cephFSHomesConfig(dir), efs} {
			_, err := RemoveHomeRemoval(t.Context(), cfg, nil, c.ledger, 9, 10, "operator ana", "")
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("%s, %s: a removal answered %v; want it refused, saying %q", name, cfg.HomesBackend(), err,
					c.says)
			}
		}
	}

	// THE LEDGER BOUND TO THIS DEPLOYMENT is no refusal of the ledger's: the removal goes on, to the cluster's
	// configuration, which this test's is a path never made, refused there before any cluster is reached.
	if _, err := RemoveHomeRemoval(t.Context(), cephFSHomesConfig(dir), nil, boundTo(deployment), 9, 10,
		"operator ana", ""); err == nil || !strings.Contains(err.Error(), "absent-ceph.conf") {
		t.Errorf("a removal against a ledger bound to this deployment answered %v; want it past the ledger's check, "+
			"at the cluster's configuration", err)
	}
}

// admissionHookLedger is the allocator with a hook run once just before an admission, which a test stages
// another party's move in.
type admissionHookLedger struct {
	*alloc.Allocator
	before func()
}

func (l *admissionHookLedger) BeginCephFSHomeRemoval(ctx context.Context, org, user int64, place, incarnation string,
	guard alloc.HomeGuard, by string,
) (alloc.HomeRemoval, error) {
	if before := l.before; before != nil {
		l.before = nil
		before()
	}

	return l.Allocator.BeginCephFSHomeRemoval(ctx, org, user, place, incarnation, guard, by)
}

// A COMMAND THAT READ THE HOME ABSENT REMOVES NONE GIVEN WHILE IT WAITED (#2278): an operator's command naming no
// removal reads the owner's home absent; before it is admitted, the owner is given a home and asks for its
// removal; the command's admission goes on with that open request, and removes nothing, the request left open and
// bound to that home, which a run named by its id then carries out.
func TestACommandThatReadTheHomeAbsentRemovesNoneGivenWhileItWaited(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	cluster := &incarnationCluster{}

	var asked alloc.HomeRemoval

	ledger := &admissionHookLedger{Allocator: f.a, before: func() {
		cluster.mu.Lock()
		cluster.home = homeSince
		cluster.mu.Unlock()

		var err error
		if asked, err = f.a.RequestHomeRemoval(ctx, 9, 10, config.HomesCephFS, "cephfs fsid homes/billet", "",
			homeSince); err != nil {
			t.Errorf("the owner's request: %v", err)
		}
	}}

	got, err := removeHomeOf(ctx, ledger, agrees{}, cluster, 9, 10, "operator ana", "", f.clock.now, f.sleepFor)
	if !errors.Is(err, ErrHomeAppeared) || got.ID != asked.ID || !got.Open || len(cluster.removed) != 0 ||
		cluster.home != homeSince {
		t.Fatalf("a command that read the home absent, the owner's request opened meanwhile: %+v, %v, removed %v; "+
			"want it refused, the request open, the home kept", got, err, cluster.removed)
	}

	if open, _, err := f.a.OpenHomeRemoval(ctx, 9, 10); err != nil || open.ID != asked.ID || open.Target != homeSince {
		t.Fatalf("the owner's request reads %+v, %v; want it open, bound to %s", open, err, homeSince)
	}

	f.past()

	if done, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator ana", asked.ID, f.clock.now,
		f.sleepFor); err != nil || !done.Removed || !slices.Equal(cluster.removed, []string{homeSince}) {
		t.Fatalf("the request carried out by its id: %+v, %v, removed %v; want it done", done, err, cluster.removed)
	}
}

// ownerTargetOf is ownerHomeTarget's resolver for cfg, whose homes ask no CephFS client.
func ownerTargetOf(t *testing.T, cfg *config.Config) homeTargetOf {
	t.Helper()

	return ownerTargetWith(t, cfg, func() (cephFSHomeReader, error) {
		return nil, errors.New("this deployment's homes are not cephfs")
	})
}

// ownerTargetWith is ownerHomeTarget's resolver for cfg over the client cephfs answers, failing the test on its
// error.
func ownerTargetWith(t *testing.T, cfg *config.Config, cephfs func() (cephFSHomeReader, error)) homeTargetOf {
	t.Helper()

	target, err := ownerHomeTarget(cfg, cephfs)
	if err != nil {
		t.Fatal(err)
	}

	return target
}

// A RUN READS ITS OWN OWNER'S HOME, AND ADMITS NOTHING ON A READ THAT FAILED (#2278): the incarnation a removal is
// bound to is the owner's it names, asked of the cluster by their ids; and a read that could not be told admits
// no removal, claims nothing and removes nothing.
func TestARunReadsItsOwnOwnersHome(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()
	cluster := &incarnationCluster{home: homeFirst, readErr: errors.New("signal: killed")}

	if _, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator ana", "", f.clock.now, f.sleepFor); err == nil ||
		len(cluster.removed) != 0 {
		t.Fatalf("a run whose read failed: %v, removed %v; want it refused, nothing removed", err, cluster.removed)
	}

	if _, open, err := f.a.OpenHomeRemoval(ctx, 9, 10); err != nil || open {
		t.Fatalf("a run whose read failed admitted a removal (%t, %v)", open, err)
	}

	cluster.readErr = nil

	done, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator ana", "", f.clock.now, f.sleepFor)
	if err != nil || !done.Removed || done.Org != 9 || done.User != 10 || done.Target != homeFirst {
		t.Fatalf("the run: %+v, %v; want owner 9/10's removal, bound to %s, done", done, err, homeFirst)
	}

	for _, o := range cluster.owners {
		if o != (agentauth.Owner{Org: 9, User: 10}) {
			t.Fatalf("the cluster was asked of %v; want owner 9/10 alone", cluster.owners)
		}
	}
}

// finishByRun records EFS removal r removed as a run does: claimed, emptied, its delete claimed, and finished by
// that run, under the target it is bound to.
func finishByRun(t *testing.T, a *alloc.Allocator, r alloc.HomeRemoval, until time.Time) {
	t.Helper()

	ctx := t.Context()

	err := a.ClaimHomeRemovalRun(ctx, r.ID, r.Target, "finisher", until)
	if err == nil {
		err = a.MarkHomeRemovalEmptied(ctx, r.ID, r.Target, "finisher", "emptied")
	}

	if err == nil {
		err = a.ClaimHomeRemovalDeleting(ctx, r.ID, r.Target, "finisher", until)
	}

	if err == nil {
		err = a.FinishHomeRemovalOfRun(ctx, r.ID, r.Target, "finisher", "operator ana", "removed")
	}

	if err != nil {
		t.Fatalf("finish removal %s by its run: %v", r.ID, err)
	}
}

// confClient is a homes client reached at whatever cluster the ceph.conf it was built with names as each question is
// asked, as the ceph client is.
type confClient struct {
	*fakeCephClient
	*incarnationCluster

	conf string
}

func (c *confClient) Where(context.Context) (string, error) {
	raw, err := os.ReadFile(c.conf)

	return "cephfs " + string(raw) + " homes/billet", err
}

func (c *confClient) PinWhere(ctx context.Context) (context.Context, string, error) {
	where, err := c.Where(ctx)

	return ctx, where, err
}

// AN OWNER'S REQUEST IS READ ON THE CLUSTER THE CONTROLLER GIVES HOMES ON (#2292): a ceph.conf replaced since the
// controller opened its client moves neither, whichever of the two asked first, and one client serves both.
func TestAnOwnersRequestIsReadWhereTheControllerGivesHomes(t *testing.T) {
	t.Parallel()

	for _, edgeFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("edge first %t", edgeFirst), func(t *testing.T) {
			t.Parallel()

			f := newRunFixture(t)
			ctx := t.Context()
			dir := t.TempDir()
			cfg := cephFSHomesConfig(dir)
			block := cfg.Server.Workspaces.Homes.CephFS
			block.ConfPath = filepath.Join(dir, "ceph.conf")

			names := func(cluster string) {
				t.Helper()

				if err := os.WriteFile(block.ConfPath, []byte(cluster), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			names("first")

			opened := 0
			shared := &controllerHomes{open: func() (*CephFSHomes, error) {
				opened++

				return newCephFSHomes(*block, ctlDeployment,
					func(c config.CephFSHomesConfig, _ string) (cephHomesClient, error) {
						return &confClient{fakeCephClient: &fakeCephClient{},
							incarnationCluster: &incarnationCluster{home: homeFirst}, conf: c.ConfPath}, nil
					})
			}}

			t.Cleanup(func() {
				if shared.homes != nil {
					shared.homes.Close()
				}
			})

			resolve := ownerTargetWith(t, cfg, func() (cephFSHomeReader, error) { return shared.client() })
			owner := agentauth.Owner{Org: 9, User: 10}

			controller := func() {
				t.Helper()

				if _, err := newWorkspaceController(cfg, f.a, nil, ctlDeployment, shared, nil, nil); err != nil {
					t.Fatal(err)
				}
			}

			if edgeFirst {
				if _, err := resolve(ctx, owner); err != nil {
					t.Fatal(err)
				}
			} else {
				controller()
			}

			names("second")

			if edgeFirst {
				controller()
			}

			if _, err := f.a.EFSHomeUID(ctx, 9, 10, alloc.EFSUIDRequest{Range: config.UIDRange{First: 1000000000,
				Last: 1000000010}}); err != nil {
				t.Fatal(err)
			}

			edge := &edgeWorkspaces{a: f.a, now: f.clock.now, homeTarget: resolve}

			got, err := edge.RequestHomeRemoval(ctx, api.WorkspaceOwner{Login: "octocat", ID: 10}, 9)
			if err != nil {
				t.Fatalf("the owner's request: %v", err)
			}

			gives, err := shared.homes.Where(ctx)
			if err != nil || gives != "cephfs first homes/billet" {
				t.Fatalf("the controller gives homes at %q, %v; want the cluster it opened", gives, err)
			}

			if r := removalOf(t, f.a, 10, got.ID); r.Place != gives || r.Target != homeFirst || opened != 1 {
				t.Fatalf("the removal is of %s at %q, over %d clients; want the controller's one, at %q", r.Target,
					r.Place, opened, gives)
			}
		})
	}
}

// AN OPEN THAT FAILED IS TRIED AGAIN, and answers the owner as could-not-tell meanwhile.
func TestAHomesClientThatCouldNotBeOpenedIsTriedAgain(t *testing.T) {
	t.Parallel()

	tries := 0
	shared := &controllerHomes{open: func() (*CephFSHomes, error) {
		tries++
		if tries == 1 {
			return nil, errors.New("no ceph.conf")
		}

		return &CephFSHomes{homes: &confClient{fakeCephClient: &fakeCephClient{},
			incarnationCluster: &incarnationCluster{home: homeFirst}, conf: os.DevNull}}, nil
	}}
	resolve := ownerTargetWith(t, cephFSHomesConfig(t.TempDir()),
		func() (cephFSHomeReader, error) { return shared.client() })
	owner := agentauth.Owner{Org: 9, User: 10}

	if _, err := resolve(t.Context(), owner); err == nil || !strings.Contains(err.Error(), "no ceph.conf") {
		t.Fatalf("a client that could not be opened answered %v; want its error", err)
	}

	for range 2 {
		if home, err := resolve(t.Context(), owner); err != nil || home.ceph.Incarnation != homeFirst || tries != 2 {
			t.Fatalf("asked again: %+v, %v, after %d opens; want the home, over the second", home, err, tries)
		}
	}
}

// THE CONTROLLER HANDS ITS ONE CLIENT TO BOTH (#2292), named from the identity it claimed the ledger as (#2278).
func TestTheControllersHomesClientIsItsEdges(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ file, fn, says string }{
		{"controlplane.go", "func (cp *ControlPlane) BecomeController(",
			"NewCephFSHomes(*cp.cfg.Server.Workspaces.Homes.CephFS, cp.deployment)"},
		{"controlplane.go", "func (c *Controller) Schedule(", "c.homes, cp.workspacesKick"},
		{"workspaces.go", "func newWorkspaceController(", "homes, err := cephHomes.client()\n\t\tif err != nil {\n" +
			"\t\t\treturn nil, err\n\t\t}\n\n\t\topts = append(opts, workspacectl.WithHomes(homes))"},
		{"edge.go", "func (c *Controller) ServeEdge(", "book: book}, c.homes,"},
		{"edge.go", "func serveEdge(", "return homes.client()"},
	} {
		if !strings.Contains(bodyOfFunc(t, c.file, c.fn), c.says) {
			t.Errorf("%s in %s does not say %q", c.fn, c.file, c.says)
		}
	}
}

// AN ABANDON MAKES NO DEPLOYMENT IDENTITY (#2278): an EFS deployment's abandon, on a host whose identity directory
// holds none, is refused and makes none.
func TestAnAbandonMakesNoDeploymentIdentity(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := cephFSHomesConfig(dir)
	cfg.Server.Workspaces.Homes = &config.HomesConfig{Backend: config.HomesEFS, EFS: &config.EFSHomesConfig{
		Region: "us-west-2", FileSystemID: "fs-0123456789abcdef0"}}

	if err := AbandonHomeRemoval(t.Context(), cfg, nil, "0123456789abcdef0123456789abcdef", "operator ana",
		false); err == nil || !strings.Contains(err.Error(), "no deployment identity") {
		t.Fatalf("an abandon with no identity answered %v; want it refused for the identity", err)
	}

	if _, found, err := state.PeekDeploymentID(dir); err != nil || found {
		t.Fatalf("after the abandon, the identity directory holds one (%t, %v); want none made", found, err)
	}
}

// A RUN THAT COULD NOT READ THE HOME NAMES THE REMOVAL OPEN (#2278): a removal open while the owner's home could not
// be read is answered beside the error, so its operator goes on with it by its id, and nothing more is done.
func TestARunThatCouldNotReadTheHomeNamesTheRemovalOpen(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()

	r, err := f.a.BeginHomeRemoval(ctx, 9, 10, config.HomesCephFS, "cephfs fsid homes/billet", homeFirst,
		"operator ana")
	if err != nil {
		t.Fatal(err)
	}

	cluster := &incarnationCluster{home: homeFirst, readErr: errors.New("signal: killed")}

	got, err := removeHomeOf(ctx, f.a, agrees{}, cluster, 9, 10, "operator bob", "", f.clock.now, f.sleepFor)
	if err == nil || got.ID != r.ID || !got.Open || !strings.Contains(err.Error(), r.ID) || len(cluster.removed) != 0 {
		t.Fatalf("a run that could not read the home: %+v, %v, removed %v; want the open removal named, nothing done",
			got, err, cluster.removed)
	}

	if after, _, err := f.a.HomeRemoval(ctx, r.ID); err != nil || after.Run != "" || after.Phase != alloc.HomeRemovalAdmitted {
		t.Fatalf("the open removal reads %+v, %v; want it untouched", after, err)
	}
}

// PinWhere answers Where, pinning nothing: a fake has one cluster.
func (f *removerFake) PinWhere(ctx context.Context) (context.Context, string, error) {
	where, err := f.Where(ctx)

	return ctx, where, err
}

// PinWhere answers Where, pinning nothing: a fake has one cluster.
func (h *heldRemover) PinWhere(ctx context.Context) (context.Context, string, error) {
	where, err := h.Where(ctx)

	return ctx, where, err
}

// PinWhere answers Where, pinning nothing: a fake has one cluster.
func (r loggingRemover) PinWhere(ctx context.Context) (context.Context, string, error) {
	where, err := r.Where(ctx)

	return ctx, where, err
}

// PinWhere answers Where, pinning nothing: a fake has one cluster.
func (r liveRemover) PinWhere(ctx context.Context) (context.Context, string, error) {
	where, err := r.Where(ctx)

	return ctx, where, err
}

// PinWhere answers Where, pinning nothing: a fake has one cluster.
func (c *incarnationCluster) PinWhere(ctx context.Context) (context.Context, string, error) {
	where, err := c.Where(ctx)

	return ctx, where, err
}

// PinWhere answers Where, pinning nothing: a fake has one cluster.
func (r *ownerHomeReader) PinWhere(ctx context.Context) (context.Context, string, error) {
	where, err := r.Where(ctx)

	return ctx, where, err
}

// OwedComputeHomesOf is none: a key owed since the admission is TestAKeyFoundForgottenSinceItsAdmissionRefusesARemoval's.
func (*removalLedgerFake) OwedComputeHomesOf(context.Context, int64, int64) (int64, error) {
	return 0, nil
}
