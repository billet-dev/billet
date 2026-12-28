package server

import (
	"context"
	"errors"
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
}

func newLostLease(t *testing.T) *lostLease {
	t.Helper()

	tiers := []config.Tier{tier("billet-4vcpu-a")}
	a := newAllocator(t, alloc.Limits{MaxVCPU: 8, MaxMemory: 64 * config.GiB}, tiers,
		alloc.WithLeaseTTL(lostLeaseTTL))
	registerDefaultHosts(t, a)

	f := &lostLease{a: a, runner: &journaledFailureRunner{allocator: a}}
	f.l = NewListener(a, tiers[0].Label, &fakeSession{}, WithRunner(f.runner),
		WithRunnerRegistry(&fakeRunnerRegistry{}), WithCleanupRetryPacing(0, 0))
	f.lease = holdRunning(t, f.l, a, tiers[0].Label, 7)
	f.name = "billet-" + f.lease.ID

	if err := a.Bind(t.Context(), f.lease.ID, f.lease.Epoch, f.lease.TargetNode); err != nil {
		t.Fatalf("bind: %v", err)
	}

	for _, phase := range []alloc.Phase{alloc.PhaseLaunching, alloc.PhaseOnline, alloc.PhaseBusy} {
		if err := a.Advance(t.Context(), f.lease.ID, f.lease.Epoch, phase); err != nil {
			t.Fatalf("advance to %s: %v", phase, err)
		}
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

	if n := cleanupCount(f.l); n != 0 {
		t.Fatalf("%s: %d destroys are owed for a job nobody said was over", when, n)
	}
}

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

		f.pass(t, t.Context())
		f.untouched(t, "once the ledger answered")

		if n, err := f.a.Reap(t.Context()); err != nil || n != 0 {
			t.Fatalf("Reap after the renewal = %d, %v", n, err)
		}

		if got, err := f.a.Lease(t.Context(), f.lease.ID); err != nil || got.Phase != alloc.PhaseBusy {
			t.Fatalf("the lease after the ledger answered = %+v, %v, want it renewed and busy", got, err)
		}
	})
}

// A LEASE THE REAPER TOOK LEAVES ITS MACHINE RUNNING AND ITS ROOM CHARGED, and the
// job's completion settles both.
func TestALostLeaseLeavesItsJobRunningUntilItsCompletion(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostLease(t)

		time.Sleep(2 * lostLeaseTTL)

		if _, err := f.a.Reap(t.Context()); err != nil {
			t.Fatalf("reap: %v", err)
		}

		f.pass(t, t.Context())

		if f.held() {
			t.Fatal("the listener kept a lease the reaper had taken, so nothing below is about a lost one")
		}

		for range 3 {
			time.Sleep(lostLeaseTTL)
			f.pass(t, t.Context())
			f.untouched(t, "after the reaper took the lease")
		}

		got, err := f.a.Lease(t.Context(), f.lease.ID)
		if err != nil || got.Phase != alloc.PhaseQuarantine || got.VCPU == 0 {
			t.Fatalf("the lost lease = %+v, %v, want it quarantined and charged", got, err)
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
			t.Fatalf("the lease after its completion: %v, want it over and its room free", err)
		}
	})
}
