package server

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/state"
)

// handedOver is the teardown's line for a handoff, written once it has done the
// destroys it owed, closed the session and left the capacity alone.
const handedOver = "handed over: handed back no capacity"

// handoffFixture is a listener with one running job that never completes and
// one destroy it owes, over a ledger a test can seal.
type handoffFixture struct {
	db      *state.DB
	a       *alloc.Allocator
	l       *Listener
	session *fakeSession
	log     *drainLog

	mu        sync.Mutex
	destroyed []int64

	hurry     chan struct{}
	hurryOnce sync.Once

	// hold makes the next poll block until the run is cancelled, and held says
	// it is blocked, so a test can change what the listener holds while no poll
	// is deciding anything.
	hold atomic.Bool
	held chan struct{}
}

// hurryUp ends a drain's wait; safe to call more than once.
func (f *handoffFixture) hurryUp() { f.hurryOnce.Do(func() { close(f.hurry) }) }

// start runs the listener and registers a cleanup that ends any drain, cancels
// and joins Run before the ledger is closed, so a regression into a drain cannot
// leave the listener running against a closed database.
func (f *handoffFixture) start(ctx context.Context, t *testing.T, cancel context.CancelFunc) *runResult {
	t.Helper()

	run := startRun(ctx, f.l)
	t.Cleanup(func() {
		f.hurryUp()
		cancel()

		select {
		case <-run.done:
		case <-time.After(30 * time.Second):
			t.Error("Run did not return during cleanup")
		}
	})

	return run
}

func (f *handoffFixture) tore(id int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, got := range f.destroyed {
		if got == id {
			return true
		}
	}

	return false
}

func newHandoffFixture(t *testing.T, opts ...Option) *handoffFixture {
	t.Helper()

	tiers := []config.Tier{tier("billet-4vcpu-handoff")}
	f := &handoffFixture{db: openState(t), session: &fakeSession{}, log: &drainLog{},
		hurry: make(chan struct{}), held: make(chan struct{}, 1)}

	a, err := alloc.New(f.db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, tiers,
		alloc.WithLeaseTTL(outlivesTheDrain))
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}
	registerHost(t, a)
	f.a = a

	var assigned atomic.Bool

	f.session.onPollCtx = func(ctx context.Context) error {
		if !f.hold.Load() {
			return nil
		}

		select {
		case f.held <- struct{}{}:
		default:
		}
		<-ctx.Done()

		return ctx.Err()
	}

	f.session.onGet = func() (*Message, error) {
		slowPoll()

		if assigned.CompareAndSwap(false, true) {
			return &Message{MessageID: 1, Assigned: []dispatch.Job{{RequestID: 11, RunID: 101}}}, nil
		}

		// No completion ever: a drain would wait for this job for as long as it ran.
		return nil, ErrNoMessage
	}

	runner := &fakeRunner{onDestroy: func(id int64) error {
		f.mu.Lock()
		f.destroyed = append(f.destroyed, id)
		f.mu.Unlock()

		return nil
	}}

	f.l = NewListener(a, tiers[0].Label, f.session,
		append([]Option{WithRunner(runner), WithDrainGrace(time.Hour), WithHurrySignal(f.hurry),
			f.log.option()}, opts...)...)

	return f
}

// owe gives the listener a destroy it owes for a job GitHub already concluded.
func (f *handoffFixture) owe(t *testing.T, id int64) {
	t.Helper()

	owesDestroy(t, f.l, f.a, f.l.tier, id, time.Now().Add(time.Hour))
}

// A STOP WHILE THE DEPLOYMENT ADMITS WORK IS A RESTART, AND IT DOES NOT WAIT FOR
// THE JOBS (#365). The job below never completes, so a drain would never end; the
// handoff returns at once, leaves the job running for the next control plane to
// re-adopt, still performs the destroy it owes, and closes the message session, which
// GitHub would otherwise hold against the next control plane for 60 to 92 seconds. A
// session that will not close ends the handoff as a crash would, and changes nothing else.
func TestAStopWhileAdmittingHandsOverWithoutWaiting(t *testing.T) {
	t.Parallel()

	t.Run("its session closes", func(t *testing.T) {
		t.Parallel()
		handsOverWithoutWaiting(t, nil, "session="+handoffSessionClosed)
	})
	t.Run("its session will not close", func(t *testing.T) {
		t.Parallel()
		handsOverWithoutWaiting(t, errors.New("GitHub answered 503"), strconv.Quote(handoffSessionLeft))
	})
}

func handsOverWithoutWaiting(t *testing.T, closeErr error, wantSession string) {
	t.Helper()

	f := newHandoffFixture(t, WithRestartHandoff())

	// WHAT THE CLOSE FOUND ALREADY DONE: a destroy owed is finished before it.
	var toreFirst atomic.Bool
	f.session.onClose = func(context.Context) error {
		toreFirst.Store(f.tore(22))

		return closeErr
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	deadline, endDeadline := context.WithTimeout(t.Context(), 30*time.Second)
	defer endDeadline()

	run := f.start(ctx, t, cancel)

	waitUntil(deadline, t, "the job to be running", func() bool { return f.l.Running() == 1 })
	f.owe(t, 22)

	// A POLL HELD OPEN while the escrow is staged, so the loop cannot hand that
	// escrow back as surplus before the stop: what this test sees released is the
	// stop's doing.
	f.hold.Store(true)
	select {
	case <-f.held:
	case <-deadline.Done():
		t.Fatal("the listener never polled again")
	}

	f.l.mu.Lock()
	runningLease := f.l.running[11]
	f.l.mu.Unlock()
	if runningLease == nil {
		t.Fatal("request 11 has no running lease")
	}

	// HELD ESCROW, which releaseAll would hand back and a handoff must not.
	if err := f.l.refillEscrowUngated(deadline, f.l.capacity()+1, 1); err != nil {
		t.Fatalf("staging held escrow: %v", err)
	}
	held := f.l.Held()
	if len(held) == 0 {
		t.Fatal("the fixture staged no held escrow, so the release could not be observed")
	}

	cancel()
	awaitRun(deadline, t, run)

	if f.log.saw(beganDraining) {
		t.Errorf("an unsealed stop drained instead of handing over:\n%s", f.log.String())
	}
	if !f.log.saw(handedOver) {
		t.Errorf("the handoff never reached its teardown:\n%s", f.log.String())
	}
	if n := f.session.closes(); n != 1 {
		t.Errorf("the handoff closed its message session %d time(s), want 1", n)
	}
	if !f.log.saw(wantSession) || (closeErr != nil && !f.log.saw(closeErr.Error())) {
		t.Errorf("the handoff did not say %s, and why:\n%s", wantSession, f.log.String())
	}
	if !toreFirst.Load() {
		t.Error("the session was closed before the destroy the handoff owed")
	}
	if f.tore(11) {
		t.Errorf("the handoff destroyed the job still running:\n%s", f.log.String())
	}
	if !f.tore(22) {
		t.Errorf("the handoff skipped the destroy it owed for a concluded job:\n%s", f.log.String())
	}

	// AND THE RUNNING JOB'S OWN LEASE IS STILL CHARGED, for the successor to adopt,
	// and so is the held escrow.
	for _, h := range append([]*alloc.Lease{runningLease}, held...) {
		got, err := f.a.Lease(t.Context(), h.ID)
		if err != nil {
			t.Fatalf("Lease %s: %v", h.ID, err)
		}
		if got.Phase == alloc.PhaseDone || got.Phase == alloc.PhaseFailed {
			t.Errorf("the handoff released held escrow %s (%s); it is reclaimed when its "+
				"renewal stops, not handed back", h.ID, got.Phase)
		}
	}
}

// A CLOSE THAT HANGS IS WAITED FOR ONLY AS LONG AS A HANDOFF MAY, even one that ignores
// its context, as a close waiting on the vendored client's mutex does; and only for the
// close grace where that is shorter.
func TestAHangingCloseHoldsAHandoffOnlyForItsBound(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		opts []Option
		want time.Duration
	}{
		"the handoff's bound":   {want: 10 * time.Second},
		"a shorter close grace": {opts: []Option{WithFinishGraces(time.Second, time.Minute)}, want: time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				let := make(chan struct{})
				began := time.Now()
				session := &fakeSession{onClose: func(ctx context.Context) error {
					// THE REQUEST ITSELF IS BOUNDED TOO, not only the wait for it.
					if at, bounded := ctx.Deadline(); !bounded || !at.Equal(began.Add(c.want)) {
						t.Errorf("the close was given until %v (%v), want %v", at, bounded, began.Add(c.want))
					}
					<-let

					return nil
				}}
				l := NewListener(nil, "tier", session, c.opts...)

				said := l.closeForHandoff(t.Context())

				if took := time.Since(began); said != handoffSessionLeft || took != c.want {
					t.Errorf("a close that hangs: %q after %s, want %q after %s", said, took, handoffSessionLeft, c.want)
				}

				close(let)
			})
		})
	}
}

// A SESSION A RECOVERY CLOSED IS NOT CLOSED AGAIN, one it is closing is waited for, and one
// that never opened needs nothing.
func TestAHandoffClosesASessionOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		if said := NewListener(nil, "tier", nil).closeForHandoff(t.Context()); said != handoffSessionNone {
			t.Errorf("a listener with no session said %q, want %q", said, handoffSessionNone)
		}

		session := &fakeSession{onClose: func(context.Context) error {
			time.Sleep(time.Second)

			return nil
		}}
		l := NewListener(nil, "tier", session)
		l.startClose(t.Context(), func() {})

		began := time.Now()
		if said := l.closeForHandoff(t.Context()); said != handoffSessionClosed || time.Since(began) != time.Second {
			t.Errorf("a close under way: %q after %s, want %q after 1s", said, time.Since(began), handoffSessionClosed)
		}
		if said := l.closeForHandoff(t.Context()); said != handoffSessionNone {
			t.Errorf("a session already closed said %q, want %q", said, handoffSessionNone)
		}
		if n := session.closes(); n != 1 {
			t.Errorf("the session was closed %d times, want once", n)
		}
	})
}

// A SESSION BEING OPENED AS THE STOP CAME IS CLOSED TOO, or it is the one the next control
// plane waits out; and one whose open failed or never answers is said to be left, since
// GitHub may have made it.
func TestAHandoffClosesASessionStillBeingOpened(t *testing.T) {
	t.Parallel()

	refused := errors.New("the open was cut short")

	for name, c := range map[string]struct {
		answers bool
		err     error
		// oldHeld leaves the old session unclosed, as a recovery whose close failed does,
		// and oldErr is what closing it answers.
		oldHeld bool
		oldErr  error
		want    string
		closes  int
		took    time.Duration
	}{
		"opened":         {answers: true, want: handoffSessionClosed, closes: 1, took: time.Second},
		"failed":         {answers: true, err: refused, want: handoffSessionLeft, took: time.Second},
		"never answered": {want: handoffSessionLeft, took: handoffCloseGrace},
		"failed over a session still held": {answers: true, err: refused, oldHeld: true,
			want: handoffSessionLeft, took: time.Second},
		"never answered over a session still held": {oldHeld: true, want: handoffSessionLeft, took: handoffCloseGrace},
		"opened over a session that would not close": {answers: true, oldHeld: true, oldErr: refused,
			want: handoffSessionClosed, closes: 1, took: time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				old, opened := &fakeSession{onClose: func(context.Context) error { return c.oldErr }}, &fakeSession{}
				oldCloses := 0
				if c.oldHeld {
					oldCloses = 1
				}
				opening := make(chan openedSession, 1)
				l := NewListener(nil, "tier", old)
				l.sessionClosed, l.opening = !c.oldHeld, opening

				if c.answers {
					time.AfterFunc(time.Second, func() { opening <- openedSession{session: opened, err: c.err} })
				}

				began := time.Now()
				said := l.closeForHandoff(t.Context())

				if took := time.Since(began); said != c.want || took != c.took {
					t.Errorf("the handoff said %q after %s, want %q after %s", said, took, c.want, c.took)
				}
				if old.closes() != oldCloses || opened.closes() != c.closes {
					t.Errorf("closed the old session %d time(s) and the new one %d, want %d and %d",
						old.closes(), opened.closes(), oldCloses, c.closes)
				}
			})
		})
	}
}

// A CONTROLLER REPLACED WHILE ITS HANDOFF FINISHED WHAT IT OWED closes nothing either.
func TestAHandoffFencedBeforeItsCloseLeavesItsSession(t *testing.T) {
	t.Parallel()

	session := &fakeSession{}
	log := &drainLog{}
	l := NewListener(nil, "tier", session, log.option(), WithLeadershipLostCheck(func() bool { return true }))

	if said := l.closeForHandoff(t.Context()); said != handoffSessionLeft || session.closes() != 0 ||
		!log.saw("replaced as controller") {
		t.Errorf("a fenced handoff said %q and closed %d session(s), want %q and 0", said, session.closes(),
			handoffSessionLeft)
	}
}

// A CONTROLLER REPLACED AFTER IT CHOSE TO HAND OVER ACTS ON NOTHING: the session it would
// close may be its successor's by then, and so may the destroy it owes.
func TestAHandoffFencedBeforeItsTeardownClosesNothing(t *testing.T) {
	t.Parallel()

	var fenced atomic.Pointer[drainLog]

	f := newHandoffFixture(t, WithRestartHandoff(), WithLeadershipLostCheck(func() bool {
		log := fenced.Load()

		return log != nil && log.saw("handing over to the next control plane")
	}))
	fenced.Store(f.log)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	deadline, endDeadline := context.WithTimeout(t.Context(), 30*time.Second)
	defer endDeadline()

	run := f.start(ctx, t, cancel)

	waitUntil(deadline, t, "the job to be running", func() bool { return f.l.Running() == 1 })
	f.owe(t, 22)

	cancel()
	awaitRun(deadline, t, run)

	if !f.log.saw("handing over to the next control plane") {
		t.Fatalf("the stop never chose to hand over:\n%s", f.log.String())
	}
	if n := f.session.closes(); n != 0 || f.tore(22) || f.tore(11) || f.log.saw(handedOver) {
		t.Errorf("a replaced controller closed %d session(s), destroyed 22=%v 11=%v:\n%s",
			n, f.tore(22), f.tore(11), f.log.String())
	}
}

// oweRecorded gives the listener a destroy it owes for a completion the ledger
// holds: one carrying GitHub's result, on a listener whose completion store was
// set before it started.
func (f *handoffFixture) oweRecorded(t *testing.T, id int64) {
	t.Helper()

	f.owe(t, id)
	if _, err := f.db.PutPendingCompletion(t.Context(), state.PendingCompletion{Tier: f.l.tier,
		RequestID: id, Result: "succeeded", MessageID: 7, LeaseID: string(workNumbered(f.l, id)),
		Outcome: "done"}); err != nil {
		t.Fatalf("PutPendingCompletion: %v", err)
	}

	f.l.mu.Lock()
	defer f.l.mu.Unlock()
	underNumber(f.l, id).job = dispatch.Job{RequestID: id, Result: "succeeded", CompletionID: 7}
}

// A HANDOFF LEAVES A RECORDED COMPLETION'S DESTROY TO THE NEXT PROCESS, which
// restores it from the ledger, rather than wait on a node for it; a destroy the
// ledger does not hold is still done before it stops.
func TestAHandoffLeavesARecordedCompletionsDestroyToTheNextProcess(t *testing.T) {
	t.Parallel()

	f := newHandoffFixture(t, WithRestartHandoff())
	f.l.completionStore = f.db

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	deadline, endDeadline := context.WithTimeout(t.Context(), 30*time.Second)
	defer endDeadline()

	run := f.start(ctx, t, cancel)

	waitUntil(deadline, t, "the job to be running", func() bool { return f.l.Running() == 1 })
	f.oweRecorded(t, 33)
	f.owe(t, 22)

	cancel()
	awaitRun(deadline, t, run)

	if !f.log.saw(handedOver) {
		t.Fatalf("the stop did not hand over:\n%s", f.log.String())
	}
	if f.tore(33) {
		t.Errorf("the handoff waited on the destroy of a completion the ledger holds:\n%s", f.log.String())
	}
	if !f.log.saw("leaving a finished job's destroy to the next control plane") {
		t.Errorf("the destroy left to the next process was not said:\n%s", f.log.String())
	}
	if !f.tore(22) {
		t.Errorf("the handoff skipped a destroy the ledger does not hold:\n%s", f.log.String())
	}
}

// WHAT A HANDOFF LEAVES, THE NEXT PROCESS DOES. A completion recorded the way a
// message records it, whose destroy failed once, is left by the handoff's
// teardown with its pending row and lease in the ledger; a fresh listener over
// that ledger restores it, destroys the compute and releases the lease.
func TestTheNextProcessDestroysWhatAHandoffLeft(t *testing.T) {
	t.Parallel()

	p := newRunnerlessPool(t, job11)
	p.l.completionStore = openState(t)
	runner := p.launchedFor11(t)

	started := job11
	started.RunnerID, started.RunnerName = 77, runner.RunnerName
	if err := p.l.handle(t.Context(), &Message{MessageID: 2, Started: []dispatch.Job{started},
		Statistics: &Statistics{TotalAssignedJobs: 1}}); err != nil {
		t.Fatalf("start job 11: %v", err)
	}

	fake, ok := p.l.runner.(*fakeRunner)
	if !ok {
		t.Fatalf("the pool's runner is a %T", p.l.runner)
	}
	destroy := fake.onDestroy
	nodeBusy := true
	fake.onDestroy = func(id int64) error {
		if nodeBusy {
			return errors.New("the node is still settling this job's cache")
		}

		return destroy(id)
	}

	finished := started
	finished.Result = "Succeeded"
	if err := p.l.handle(t.Context(), &Message{MessageID: 3, Completed: []dispatch.Job{finished},
		Statistics: &Statistics{TotalAssignedJobs: 0}}); err != nil {
		t.Fatalf("complete job 11: %v", err)
	}
	p.l.mu.Lock()
	owed := underNumber(p.l, 11)
	p.l.mu.Unlock()
	if owed == nil || owed.job.Result == "" {
		t.Fatalf("the failed destroy left no obligation carrying the result: %+v", owed)
	}

	nodeBusy = false
	p.l.handingOff = true
	p.l.destroyAll(t.Context(), false, nil)
	if slices.Contains(p.destroyed, 11) {
		t.Fatal("the handoff destroyed job 11's compute itself")
	}

	rows, err := p.l.completionStore.PendingCompletions(t.Context(), p.l.tier)
	if err != nil {
		t.Fatalf("PendingCompletions: %v", err)
	}
	if !slices.ContainsFunc(rows, func(row state.PendingCompletion) bool {
		return row.RequestID == 11 && !row.Retired && row.LeaseID == runner.LeaseID
	}) {
		t.Fatalf("the ledger does not hold job 11's completion with its lease for the next process: %+v", rows)
	}

	p.restartHeld(t, 0)
	p.l.retryCleanup(t.Context())

	if !slices.Contains(p.destroyed, 11) {
		t.Fatalf("the next process did not destroy what the handoff left: destroyed %v", p.destroyed)
	}
	// A RELEASED LEASE IS NO LONGER A LIVE ONE, which is how the ledger answers.
	if lease, err := p.a.Lease(t.Context(), runner.LeaseID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Errorf("job 11's lease after the next process destroyed its compute: %+v, %v; want it released",
			lease, err)
	}
}

// A SEALED STOP STILL DESTROYS A RECORDED COMPLETION: the deployment is leaving,
// and no next process will restore it.
func TestASealedStopStillDestroysARecordedCompletion(t *testing.T) {
	t.Parallel()

	f := newHandoffFixture(t, WithRestartHandoff())
	f.l.completionStore = f.db

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	deadline, endDeadline := context.WithTimeout(t.Context(), 30*time.Second)
	defer endDeadline()

	run := f.start(ctx, t, cancel)

	waitUntil(deadline, t, "the job to be running", func() bool { return f.l.Running() == 1 })
	f.oweRecorded(t, 33)
	if _, err := f.db.Seal(t.Context(), state.SealRequest{
		Provenance: state.ProvenanceOperator, Reason: "leaving", Actor: "ops",
	}); err != nil {
		t.Fatalf("Seal: %v", err)
	}

	cancel()
	awaitDrainStart(deadline, t, f.log, run)
	f.hurryUp()
	awaitRun(deadline, t, run)

	if !f.tore(33) {
		t.Errorf("a sealed stop left a recorded completion's destroy undone:\n%s", f.log.String())
	}
}

// A SEALED STOP IS THE DEPLOYMENT LEAVING, AND IT STILL DRAINS: an operator who
// sealed asked for exactly that, and the drain closes the session when it ends.
func TestASealedStopStillDrains(t *testing.T) {
	t.Parallel()

	f := newHandoffFixture(t, WithRestartHandoff())

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	deadline, endDeadline := context.WithTimeout(t.Context(), 30*time.Second)
	defer endDeadline()

	run := f.start(ctx, t, cancel)

	waitUntil(deadline, t, "the job to be running", func() bool { return f.l.Running() == 1 })

	if _, err := f.db.Seal(t.Context(), state.SealRequest{
		Provenance: state.ProvenanceOperator, Reason: "leaving", Actor: "ops",
	}); err != nil {
		t.Fatalf("Seal: %v", err)
	}

	cancel()
	awaitDrainStart(deadline, t, f.log, run)

	// The job never completes, so the second signal ends the wait.
	f.hurryUp()
	awaitRun(deadline, t, run)

	if f.log.saw(handedOver) {
		t.Errorf("a sealed stop handed over:\n%s", f.log.String())
	}
	if n := f.session.closes(); n != 1 {
		t.Errorf("a sealed stop closed its session %d time(s), want 1", n)
	}
	if f.tore(11) {
		t.Errorf("the drain destroyed the job still running:\n%s", f.log.String())
	}
}

// A STOP THAT CANNOT READ ADMISSION IS NOT ENTITLED TO CALL ITSELF A RESTART.
func TestAStopThatCannotReadAdmissionDrains(t *testing.T) {
	t.Parallel()

	f := newHandoffFixture(t, WithRestartHandoff())

	if err := f.db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if f.l.handsOff(ctx) {
		t.Error("a stop that could not read admission chose to hand over")
	}
	if !f.log.saw("drains rather than handing over") {
		t.Errorf("the unreadable admission was not reported:\n%s", f.log.String())
	}
}

// WITHOUT THE OPTION NOTHING CHANGES: every other caller of the listener keeps
// the drain it was written against.
func TestAListenerWithoutTheOptionNeverHandsOver(t *testing.T) {
	t.Parallel()

	f := newHandoffFixture(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if f.l.handsOff(ctx) {
		t.Error("a listener without WithRestartHandoff chose to hand over")
	}
}

// The option has to survive the trip from the control plane to every listener.
func TestTheStopHandoffReachesEveryListener(t *testing.T) {
	t.Parallel()

	s := New(nil, nil, nil, "owner", nil, WithStopHandoff())

	l := NewListener(nil, "tier", nil, s.listenerOpts(s.prov)...)
	if !l.restartHandoff {
		t.Fatal("the stop handoff never reached the listener")
	}
}

// A CANCELLATION THAT ENDS RUN BEFORE ITS LOOP IS DECIDED THE SAME WAY, so a stop
// arriving during startup is not closed and released as if the deployment were
// leaving.
func TestAStopDuringStartupIsDecidedLikeAnyOther(t *testing.T) {
	t.Parallel()

	live := newHandoffFixture(t, WithRestartHandoff())
	live.l.noteStop(t.Context())
	if live.l.handingOff {
		t.Error("a startup failure with no stop asked was taken for a handoff")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	f := newHandoffFixture(t, WithRestartHandoff())
	f.l.noteStop(ctx)
	if !f.l.handingOff {
		t.Error("a stop during startup while admitting was not a handoff")
	}
}

// BOTH WAYS RUN CAN END BEFORE ITS LOOP ASK THE SAME QUESTION. The test above calls
// noteStop directly, so this is what notices a call site removed from Run.
func TestRunDecidesAStopAtEveryEarlyReturn(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("listener.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)

	for _, call := range []string{
		"if err := l.refreshAdoptedCapacity(ctx); err != nil {\n\t\tl.noteStop(ctx)",
		"if err := l.reconcilePool(ctx, l.observed.TotalAssignedJobs); err != nil {\n\t\t\tl.noteStop(ctx)",
	} {
		if !strings.Contains(source, call) {
			t.Errorf("Run no longer decides a stop before returning here:\n%s", call)
		}
	}
}
