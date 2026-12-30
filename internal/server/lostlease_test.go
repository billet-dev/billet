package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
)

const lostLeaseTTL = 30 * time.Second

// lostLease is a listener renewing one job that runs on its node.
type lostLease struct {
	a      *alloc.Allocator
	l      *Listener
	runner *journaledFailureRunner
	lease  *alloc.Lease
	name   string
	log    *bytes.Buffer
	told   *recordedTimings
}

func newLostLease(t *testing.T) *lostLease {
	t.Helper()

	tiers := []config.Tier{tier("billet-4vcpu-a")}
	a := newAllocator(t, alloc.Limits{MaxVCPU: 8, MaxMemory: 64 * config.GiB}, tiers,
		alloc.WithLeaseTTL(lostLeaseTTL))

	f := &lostLease{a: a, runner: &journaledFailureRunner{allocator: a}, log: &bytes.Buffer{},
		told: &recordedTimings{}}
	timings := &ListenerTimings{}
	timings.Observe(f.told)
	f.l = NewListener(a, tiers[0].Label, &fakeSession{}, WithRunner(f.runner),
		WithRunnerRegistry(&fakeRunnerRegistry{}), WithCleanupRetryPacing(0, 0), WithBackgroundLaunches(),
		WithTimings(timings), WithLogger(slog.New(slog.NewTextHandler(f.log, nil))))
	f.lease = holdRunning(t, f.l, a, tiers[0].Label, 7)
	f.name = "billet-" + f.lease.ID

	if err := a.Bind(t.Context(), f.lease.ID, f.lease.Epoch, f.lease.TargetNode); err != nil {
		t.Fatalf("bind: %v", err)
	}

	// WHERE A NODE LEAVES IT: a job starting on its runner moves the runner's row, not
	// the lease.
	if err := a.Advance(t.Context(), f.lease.ID, f.lease.Epoch, alloc.PhaseLaunching); err != nil {
		t.Fatalf("advance to launching: %v", err)
	}

	if err := a.RegisterPoolRunner(t.Context(), alloc.PoolRunner{LeaseID: f.lease.ID, Tier: tiers[0].Label,
		LaunchRequestID: 7, RunnerID: 71, RunnerName: f.name}); err != nil {
		t.Fatalf("journal the runner: %v", err)
	}

	if _, err := a.StartPoolRunner(t.Context(), f.lease.ID, tiers[0].Label, 71, f.name, 7, 9, "J-1",
		alloc.JobIdentity{}); err != nil {
		t.Fatalf("start its job: %v", err)
	}

	f.pass(t, t.Context())

	if !f.held() {
		t.Fatal("the listener does not hold the job it is running, so nothing below is about it")
	}

	return f
}

// pass is one heartbeat whose ledger answers as its context lets it, and one cleanup pass
// after it, on a ledger that answers.
func (f *lostLease) pass(t *testing.T, ledger context.Context) {
	t.Helper()

	f.l.heartbeatPass(ledger)

	// BEFORE THE CLEANUP PASS, which would spend a destroy owed here and empty this.
	if n := cleanupCount(f.l); n != 0 {
		t.Fatalf("a heartbeat left %d destroys owed for a job nobody said was over", n)
	}

	f.l.retryCleanup(t.Context())
	f.l.attempts.Wait()
}

func (f *lostLease) held() bool {
	f.l.mu.Lock()
	defer f.l.mu.Unlock()

	return f.l.running[7] != nil
}

// untouched fails if anything asked for the machine to be ended, or will.
func (f *lostLease) untouched(t *testing.T, when string) {
	t.Helper()

	if len(f.runner.destroyed) != 0 {
		t.Fatalf("%s: the running job's machine was ended (%v); only its renewal had failed",
			when, f.runner.destroyed)
	}
}

// charged is the room the ledger counts as used.
func (f *lostLease) charged(t *testing.T) int {
	t.Helper()

	usage, err := f.a.Usage(t.Context())
	if err != nil {
		t.Fatalf("usage: %v", err)
	}

	return usage.VCPU
}

// said is how many lines of the listener's log carry phrase.
func (f *lostLease) said(phrase string) int {
	return strings.Count(f.log.String(), phrase)
}

const (
	saidSilent = "the ledger has not renewed this tier's running jobs"
	saidBack   = "the ledger answers again"
)

// A LEDGER THAT DOES NOT ANSWER NEVER ENDS A RUNNING JOB, however long it is silent,
// and the listener renews the lease again as soon as it answers.
func TestASilentLedgerNeverEndsARunningJob(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostLease(t)

		silent, cancel := context.WithCancel(t.Context())
		cancel()

		for range 6 {
			time.Sleep(lostLeaseTTL)
			f.pass(t, silent)
			f.untouched(t, "while the ledger was silent")

			if !f.held() {
				t.Fatal("silence alone took a running job's lease from the listener that renews it")
			}
		}

		if f.said(saidSilent) != 1 || f.said("silent=1m0s running=1") != 1 || f.said(saidBack) != 0 || f.told.silent != 1 {
			t.Fatalf("the silence was told %d times to the metric and in the log as:\n%s", f.told.silent, f.log)
		}

		f.pass(t, t.Context())
		f.untouched(t, "once the ledger answered")

		if f.said(saidBack) != 1 || f.said("silent=3m0s renewed=1 expired=0") != 1 {
			t.Fatalf("the ledger's return was not said once with how long it took:\n%s", f.log)
		}

		if _, err := f.a.Reap(t.Context()); err != nil {
			t.Fatalf("reap after the renewal: %v", err)
		}

		if got, err := f.a.Lease(t.Context(), f.lease.ID); err != nil || got.Phase != alloc.PhaseLaunching {
			t.Fatalf("the lease after the ledger answered = %+v, %v, want it renewed as it was", got, err)
		}

		f.pass(t, t.Context())

		if f.said(saidBack) != 1 {
			t.Fatalf("the ledger's return was said again:\n%s", f.log)
		}
	})
}

// A LEASE THE REAPER TOOK LEAVES ITS MACHINE RUNNING AND ITS ROOM CHARGED, and the
// job's completion settles both.
func TestALostLeaseLeavesItsJobRunningUntilItsCompletion(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostLease(t)

		running := f.charged(t)
		if running == 0 {
			t.Fatal("a running job charges nothing, so nothing below is about its room")
		}

		// THE LEDGER WAS SILENT FIRST, and the reaper is ahead of the renewal when it answers.
		silent, cancel := context.WithCancel(t.Context())
		cancel()

		for range 3 {
			time.Sleep(lostLeaseTTL)
			f.pass(t, silent)
		}

		if _, err := f.a.Reap(t.Context()); err != nil {
			t.Fatalf("reap: %v", err)
		}

		f.pass(t, t.Context())

		if f.held() {
			t.Fatal("the listener kept a lease the reaper had taken, so nothing below is about a lost one")
		}

		if f.said("silent=1m30s renewed=0 expired=1") != 1 {
			t.Fatalf("the ledger's return does not say the lease had expired:\n%s", f.log)
		}

		for range 3 {
			time.Sleep(lostLeaseTTL)
			f.pass(t, t.Context())
			f.untouched(t, "after the reaper took the lease")
		}

		got, err := f.a.Lease(t.Context(), f.lease.ID)
		if err != nil || got.Phase != alloc.PhaseQuarantine {
			t.Fatalf("the lost lease = %+v, %v, want it quarantined", got, err)
		}

		if now := f.charged(t); now != running {
			t.Fatalf("the lost lease charges %d vCPU, want its machine's %d", now, running)
		}

		if err := f.l.handle(t.Context(), &Message{MessageID: 5, Completed: []dispatch.Job{{RequestID: 7,
			RunnerID: 71, RunnerName: f.name, JobID: "J-1", RunID: 9, Result: "succeeded"}}}); err != nil {
			t.Fatalf("its completion: %v", err)
		}

		f.l.retryCleanup(t.Context())
		f.l.attempts.Wait()

		if len(f.runner.destroyed) != 1 || f.runner.destroyed[0] != 7 {
			t.Fatalf("destroys after the completion = %v, want its machine ended once", f.runner.destroyed)
		}

		if _, err := f.a.Lease(t.Context(), f.lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
			t.Fatalf("the lease after its completion: %v, want it over", err)
		}

		if now := f.charged(t); now != 0 {
			t.Fatalf("%d vCPU are charged after the completion, want none", now)
		}
	})
}

// A LEASE THAT IS OVER ALTOGETHER leaves the listener too, and its machine is its node's
// orphan, never this listener's to end.
func TestARunningLeaseThatIsOverIsLetGoWithoutADestroy(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostLease(t)

		if err := f.a.Release(t.Context(), f.lease.ID, f.lease.Epoch, alloc.PhaseFailed); err != nil {
			t.Fatalf("end the lease: %v", err)
		}

		f.pass(t, t.Context())

		if f.held() {
			t.Fatal("the listener goes on renewing a lease the ledger says is over")
		}

		f.untouched(t, "after its lease ended")
	})
}

// `billet drain` STILL WAITS FOR A JOB WHOSE LEASE WAS LOST, for one host and for the
// deployment: the ledger counts the quarantined lease, and once a lease is over it takes
// the host's own word that it runs nothing.
func TestADrainedHostNeverHidesAJobWhoseLeaseWasLost(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostLease(t)
		host := f.lease.TargetNode

		if err := f.a.CordonNode(t.Context(), host, "tester"); err != nil {
			t.Fatalf("cordon the host: %v", err)
		}

		drain := func() alloc.NodeDrain {
			t.Helper()

			got, err := f.a.NodeDrainState(t.Context(), host)
			if err != nil || !got.Cordoned {
				t.Fatalf("the host's drain = %+v, %v, want it cordoned", got, err)
			}

			return got
		}

		// saysEmpty is the host answering that it runs nothing for the whole proof span.
		saysEmpty := func() {
			t.Helper()

			for range 2 {
				fence, found, err := f.a.NodeFenceOf(t.Context(), host)
				if err != nil || !found {
					t.Fatalf("the host's fence: %v, found %v", err, found)
				}

				if err := f.a.RecordCordonClearance(t.Context(), alloc.CordonClearanceObservation{Node: host,
					CordonedAt: drain().CordonedAt, Fence: fence, Empty: true, AskedAt: time.Now()}); err != nil {
					t.Fatalf("record the host's answer: %v", err)
				}

				time.Sleep(alloc.CordonProofSpan)
			}
		}

		time.Sleep(2 * lostLeaseTTL)

		if _, err := f.a.Reap(t.Context()); err != nil {
			t.Fatalf("reap: %v", err)
		}

		f.pass(t, t.Context())

		if f.held() {
			t.Fatal("the listener still holds the lease, so nothing below is about a lost one")
		}

		saysEmpty()

		if got := drain(); got.Leases != 1 || got.Drained() {
			t.Fatalf("the host's drain with a lost lease's job = %+v, want it waited for", got)
		}

		quiet, err := f.a.Quiescence(t.Context())
		if err != nil || len(quiet.Outstanding) != 1 || quiet.Outstanding[0].ID != f.lease.ID {
			t.Fatalf("the deployment's drain waits for %+v, %v, want the lost lease", quiet.Outstanding, err)
		}

		lost, err := f.a.Lease(t.Context(), f.lease.ID)
		if err != nil {
			t.Fatalf("read the lost lease: %v", err)
		}

		if err := f.a.Release(t.Context(), lost.ID, lost.Epoch, alloc.PhaseFailed); err != nil {
			t.Fatalf("end the lease: %v", err)
		}

		if got := drain(); got.Leases != 0 || got.Drained() {
			t.Fatalf("the host's drain once the lease is over = %+v, want the host still asked", got)
		}

		saysEmpty()

		if got := drain(); !got.Drained() {
			t.Fatalf("the host's drain after its own word = %+v, want it drained", got)
		}
	})
}

// A FAILED LAUNCH'S LEASE IS NOT A RUNNING JOB'S. Its node said nothing runs, and a ledger
// that stopped answering kept its release from landing: renewed for good, it would hold its
// room for a machine that is not there.
func TestASilentLedgerDoesNotKeepAFailedLaunchsLease(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostLease(t)

		silent, cancel := context.WithCancel(t.Context())
		cancel()

		// THE LOOKUP HAS A BUDGET OF ITS OWN, spent before the ledger answers it.
		f.l.releaseGrace = -time.Second

		if started, err := f.l.launchSettled(silent, f.lease, dispatch.Job{RequestID: 7},
			errors.New("the node could not start it")); started || err != nil {
			t.Fatalf("the failed launch = %v, %v", started, err)
		}

		if !f.held() || f.said("could not say what a failed launch registered") != 1 || !f.l.launchUnsettled(workNumbered(f.l, 7)) {
			t.Fatal("the launch was settled, so nothing below is about one that could not be")
		}

		for range 2 {
			time.Sleep(lostLeaseTTL)
			f.l.heartbeatPass(silent)
		}

		if f.held() {
			t.Fatal("a lease whose node said nothing runs was kept through the silence, and would be renewed for good")
		}

		if f.said(saidSilent) != 0 || f.l.lostRunning() != 0 {
			t.Fatalf("a failed launch was told as a running job:\n%s", f.log)
		}

		// ITS QUESTION OUTLIVES IT, and asks for nothing to be ended meanwhile.
		if !f.l.launchUnsettled(workNumbered(f.l, 7)) {
			t.Fatal("nothing will ask again what the launch registered")
		}
		f.untouched(t, "while the question was open")
	})
}

// A LATE FAILURE NEVER TOUCHES THE REQUEST'S NEWER LEASE. The first launch waited until its
// lease was lost, GitHub's redelivery bought another, and only then did the first one fail.
func TestALateFailedLaunchLeavesTheRequestsNewerLeaseAlone(t *testing.T) {
	t.Parallel()

	for name, failure := range map[string]error{
		"nothing ran":      errors.New("the lease is no longer this launch's"),
		"kept by its node": dispatch.ErrCustody,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f := newLostLease(t)

				older := *f.lease
				older.ID = strings.Repeat("0", len(f.lease.ID))

				if started, err := f.l.launchSettled(t.Context(), &older, dispatch.Job{RequestID: 7}, failure); started ||
					err != nil {
					t.Fatalf("the late failure = %v, %v", started, err)
				}

				if !f.held() {
					t.Fatal("an older launch's failure took the newer lease from the listener that renews it")
				}

				f.untouched(t, "after an older launch failed")

				if n := cleanupCount(f.l); n != 0 {
					t.Fatalf("an older launch's failure left %d obligations under the newer lease's request", n)
				}
			})
		})
	}
}

// drainWithARunningJob starts a listener whose one job runs on and whose GitHub has no more
// to say, and stops it once the job runs.
func drainWithARunningJob(t *testing.T, dl *drainLog, ttl time.Duration, opts ...Option) (
	*alloc.Allocator, *Listener, *runResult,
) {
	t.Helper()

	tiers := []config.Tier{tier("billet-4vcpu-a")}
	a := newAllocator(t, alloc.Limits{MaxVCPU: 8, MaxMemory: 64 * config.GiB}, tiers, alloc.WithLeaseTTL(ttl))

	var assigned atomic.Bool

	session := &fakeSession{}
	session.onGet = func() (*Message, error) {
		if assigned.CompareAndSwap(false, true) {
			return &Message{MessageID: 1, Assigned: []dispatch.Job{{RequestID: 11, RunID: 101}}}, nil
		}

		slowPoll()

		return nil, ErrNoMessage
	}

	hurry := make(chan struct{})
	l := NewListener(a, tiers[0].Label, session, append([]Option{WithDrainGrace(time.Hour),
		WithHurrySignal(hurry), dl.option()}, opts...)...)

	ctx, cancel := context.WithCancel(t.Context())
	run := startRun(ctx, l)

	t.Cleanup(func() {
		cancel()

		if !run.has() {
			close(hurry)
			<-run.done
		}
	})

	deadline, endDeadline := context.WithTimeout(t.Context(), 30*time.Second)
	defer endDeadline()

	waitUntil(deadline, t, "the job to be running", func() bool { return l.Running() == 1 })
	cancel()
	awaitDrainStart(deadline, t, dl, run)

	return a, l, run
}

// A CONTROLLER THAT WAS REPLACED DOES NOT WAIT FOR JOBS IT CAN NO LONGER SETTLE. Every
// write it makes is refused, which reads as a silent ledger, so the job would stay in its
// books for good, and with it the session its successor needs.
func TestAReplacedControllersDrainDoesNotWaitForARunningJob(t *testing.T) {
	t.Parallel()

	var (
		dl     drainLog
		fenced atomic.Bool
		ended  atomic.Int32
	)

	_, l, run := drainWithARunningJob(t, &dl, outlivesTheDrain,
		WithLeadershipLostCheck(fenced.Load),
		WithRunner(&fakeRunner{onDestroy: func(int64) error {
			ended.Add(1)

			return nil
		}}))

	if run.has() || l.Running() != 1 {
		t.Fatalf("the drain ended while this was still the controller:\n%s", dl.String())
	}

	fenced.Store(true)

	select {
	case <-run.done:
	case <-time.After(30 * time.Second):
		t.Fatalf("a replaced controller goes on waiting for a job it cannot settle:\n%s", dl.String())
	}

	if !dl.saw("another control plane holds the claim") || dl.saw(finishedEarly) {
		t.Errorf("the drain does not say why it stopped waiting:\n%s", dl.String())
	}

	if n := ended.Load(); n != 0 {
		t.Errorf("the replaced controller ended %d machines, want none", n)
	}
}

// A DRAIN THAT LOST A RUNNING JOB'S LEASE does not say that everything finished.
func TestADrainThatLostARunningJobsLeaseSaysSo(t *testing.T) {
	t.Parallel()

	var dl drainLog

	a, l, run := drainWithARunningJob(t, &dl, 600*time.Millisecond, WithRunner(&fakeRunner{}))

	l.mu.Lock()
	lease := l.running[11]
	l.mu.Unlock()

	if lease == nil {
		t.Fatalf("the job is not in the listener's books, so nothing below is about its lease:\n%s", dl.String())
	}

	if err := a.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseFailed); err != nil {
		t.Fatalf("end the lease under its listener: %v", err)
	}

	select {
	case <-run.done:
	case <-time.After(30 * time.Second):
		t.Fatalf("the drain never ended:\n%s", dl.String())
	}

	if dl.saw(finishedEarly) || !dl.saw("nothing is left to wait for here") {
		t.Errorf("the drain says a job finished that it only lost the lease of:\n%s", dl.String())
	}
}

// THE SAME FOR ONE THAT SUCCEEDS LATE, and for a member whose retirement ends late: what is
// the newer lease's stays its own, and no machine is asked to end by a request two had.
func TestALateLaunchOrRetirementLeavesTheRequestsNewerLeaseAlone(t *testing.T) {
	t.Parallel()

	older := strings.Repeat("0", 32)

	for name, late := range map[string]func(*testing.T, *lostLease){
		"a launch that succeeded": func(t *testing.T, f *lostLease) {
			t.Helper()

			lease := *f.lease
			lease.ID = older

			if started, err := f.l.launchSettled(t.Context(), &lease, dispatch.Job{RequestID: 7}, nil); started ||
				err != nil {
				t.Fatalf("the late success = %v, %v", started, err)
			}
		},
		"a retired member": func(_ *testing.T, f *lostLease) {
			f.l.dropPoolMember(alloc.PoolRunner{LeaseID: older, LaunchRequestID: 7})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f := newLostLease(t)

				late(t, f)

				if !f.held() {
					t.Fatal("the newer lease left the listener that renews it")
				}

				f.untouched(t, "after an older lease's end")
			})
		})
	}
}

// A SILENCE IS DATED FROM ITS OLDEST RENEWAL, counts every running job it covers, and keeps
// count of the leases lost when the ledger comes back a batch at a time.
func TestALedgersSilenceIsDatedAndCountedWhole(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostLease(t)

		time.Sleep(lostLeaseTTL / 3)

		second := holdRunning(t, f.l, f.a, "billet-4vcpu-a", 8)

		silent, cancel := context.WithCancel(t.Context())
		cancel()

		f.l.mu.Lock()
		f.l.confirmed[second.ID] = time.Now()
		f.l.mu.Unlock()

		time.Sleep(2 * lostLeaseTTL)
		f.pass(t, silent)

		if f.said("silent=1m10s running=2") != 1 {
			t.Fatalf("the silence is not dated from its oldest renewal, or misses a job:\n%s", f.log)
		}

		// ONE BATCH ANSWERS, and says its lease is lost; the other still does not.
		f.l.mu.Lock()
		f.l.silence.begin()
		first := f.l.renewed(second, alloc.ErrFenced, time.Now(), true)
		other := f.l.renewed(f.lease, context.DeadlineExceeded, time.Now(), true)
		f.l.saySilence()
		delete(f.l.running, 8)
		f.l.mu.Unlock()

		if first != renewalLost || other != renewalUnknown || f.said(saidBack) != 0 {
			t.Fatalf("a ledger that answered in part = %v, %v, said back %d times", first, other, f.said(saidBack))
		}

		f.pass(t, t.Context())

		if f.said("renewed=1 expired=1") != 1 {
			t.Fatalf("the return does not count the lease lost before it:\n%s", f.log)
		}

		// A LEASE LOST WHILE THE LEDGER ANSWERS belongs to no silence, the next one included.
		f.l.mu.Lock()
		f.l.silence.begin()
		f.l.renewed(second, alloc.ErrFenced, time.Now(), true)
		f.l.saySilence()
		f.l.mu.Unlock()

		time.Sleep(2 * lostLeaseTTL)
		f.pass(t, silent)
		f.pass(t, t.Context())

		if f.said("renewed=1 expired=0") != 1 {
			t.Fatalf("a silence counts a lease lost before it began:\n%s", f.log)
		}
	})
}

// A LEASE AN OPERATOR'S FORCE HOLDS IS NOT RENEWED, and that is an answer: it neither begins
// a silence nor keeps one open.
func TestAForceUnderWayIsNoSilence(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostLease(t)

		time.Sleep(2 * lostLeaseTTL)

		answer := func(err error) renewal {
			f.l.mu.Lock()
			defer f.l.mu.Unlock()

			f.l.silence.begin()
			defer f.l.saySilence()

			return f.l.renewed(f.lease, err, time.Now(), !f.l.gone[f.lease.ID])
		}

		if got := answer(alloc.ErrForceRelease); got != renewalUnknown || f.said(saidSilent) != 0 {
			t.Fatalf("a refusal for a force = %v, and was told as a silence:\n%s", got, f.log)
		}

		answer(context.DeadlineExceeded)

		if f.said(saidSilent) != 1 {
			t.Fatalf("a real silence was not said, so nothing below is about its end:\n%s", f.log)
		}

		answer(alloc.ErrForceRelease)

		if f.said(saidBack) != 1 {
			t.Fatalf("the ledger answered and the silence is still open:\n%s", f.log)
		}

		// THE SAME FOR A LEASE RENEWED A MOMENT AGO, whose refusal is as much of an answer.
		answer(context.DeadlineExceeded)

		f.l.mu.Lock()
		f.l.confirmed[f.lease.ID] = time.Now()
		f.l.mu.Unlock()

		answer(alloc.ErrForceRelease)

		if f.said(saidSilent) != 2 || f.said(saidBack) != 2 {
			t.Fatalf("a refusal of a lately renewed lease left the silence open:\n%s", f.log)
		}

		// AND FOR ONE WHOSE MACHINE IS KNOWN TO BE GONE, which is no running job's.
		f.l.mu.Lock()
		f.l.confirmed[f.lease.ID] = time.Now().Add(-2 * lostLeaseTTL)
		f.l.mu.Unlock()
		answer(context.DeadlineExceeded)
		f.l.provedGone(f.lease.ID)

		f.l.mu.Lock()
		f.l.confirmed[f.lease.ID] = time.Now()
		f.l.mu.Unlock()
		answer(alloc.ErrForceRelease)

		if f.said(saidSilent) != 3 || f.said(saidBack) != 3 {
			t.Fatalf("a refusal for a machine known gone left the silence open:\n%s", f.log)
		}
	})
}

// A RETIREMENT TAKES ITS OWN LEASE OUT OF BOTH BOOKS, and another lease of the request out of
// neither: a promise is one GitHub was told of, and its request can be the retired member's.
func TestARetirementDropsItsOwnLeaseAlone(t *testing.T) {
	t.Parallel()

	for _, own := range []bool{true, false} {
		t.Run(fmt.Sprintf("own=%t", own), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f := newLostLease(t)

				member := alloc.PoolRunner{LeaseID: f.lease.ID, LaunchRequestID: 7}
				if !own {
					member.LeaseID = strings.Repeat("0", 32)
				}

				f.l.mu.Lock()
				f.l.acquiring[7] = &promise{lease: f.lease, at: time.Now()}
				f.l.mu.Unlock()

				f.l.dropPoolMember(member)

				f.l.mu.Lock()
				_, promised := f.l.acquiring[7]
				_, running := f.l.running[7]
				f.l.mu.Unlock()

				if promised == own || running == own {
					t.Fatalf("after the retirement: promised %t, running %t", promised, running)
				}
			})
		})
	}
}
