package e2e

import (
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/fakeactions"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/simulated"
)

// AN UPGRADE ENDS NO JOB. The control plane is away for longer than a lease lives and the
// node restarts in the same upgrade, leaving its guest running: the lease is quarantined
// when the next control plane starts, and a node process that never launched the job adopts
// it. Both halves of what the ledger can know of the runner are held: its job named, and
// its job not yet heard of. A new process holds no lost lease, so this holds the claim that
// an upgrade is not such a loss, and not the cleanup's own rule (lostlease_test.go).
func TestAnUpgradeLongerThanALeaseEndsNoJob(t *testing.T) {
	for _, named := range []bool{true, false} {
		name := "the job is named"
		if !named {
			name = "the job's start was never heard"
		}

		t.Run(name, func(t *testing.T) {
			const requestID = 5301

			s, clock := multiDayStack(t,
				withBackend(config.ProviderSimulated, simulatedBackend(simulated.NewHost())))
			s.plane.runsUnknown = true

			s.plane.queue(fakeactions.StatisticsJSON(1, 0),
				fakeactions.JobJSON("JobAvailable", requestID, "push", testTier))
			stop := s.runBarrierStack(t)
			awaitTrue(t, "billet never bid for the job", func() bool { return len(s.plane.acquiredIDs()) > 0 })
			s.plane.queue(fakeactions.StatisticsJSON(0, 1),
				fakeactions.JobJSON("JobAssigned", requestID, "push", testTier))

			names := s.awaitOneRunning(t)
			leaseID, _ := provider.LeaseOf(names[0])

			s.plane.mu.Lock()
			s.plane.runnerBusy = true
			s.plane.mu.Unlock()

			if named {
				started := fakeactions.JobFields{RunnerID: 99, RunnerName: names[0]}
				s.plane.queue(fakeactions.StatisticsJSON(0, 1),
					started.Apply(fakeactions.JobJSON("JobStarted", requestID, "push", testTier)))
				awaitTrue(t, "the job's start was never recorded", func() bool {
					rec, err := s.alloc.Job(t.Context(), leaseID)

					return err == nil && rec.StartedAt != ""
				})
			}

			stop()
			s.closeDB()
			clock.advance(8 * time.Minute)

			next := newStackIn(t, s.dir, s.plane, append([]stackOpt{overTheWire,
				withClock(clock.now), withReapInterval(100 * time.Millisecond)}, s.sameBackend()...)...)
			stopNext := next.runBarrierStack(t)

			// HELD BY THE NODE THAT ADOPTED IT, past the quarantine the restart began with.
			awaitTrue(t, "the restarted node never took the job's lease back", func() bool {
				lease, err := next.alloc.Lease(t.Context(), leaseID)

				return err == nil && lease.Phase == alloc.PhaseCustody
			})
			next.assertStillRunning(t, leaseID)

			// SEVERAL REAPS AND TENDS LATER it is still there, and still charged.
			time.Sleep(2 * time.Second)
			next.assertStillRunning(t, leaseID)
			if lease, err := next.alloc.Lease(t.Context(), leaseID); err != nil || lease.VCPU == 0 {
				t.Errorf("lease = %+v, %v; a running job's room was given back", lease, err)
			}
			if row, err := next.alloc.PoolRunnerByLease(t.Context(), leaseID); err != nil ||
				row.Status != alloc.PoolRunnerBusy {
				t.Errorf("the runner is recorded %q, %v; want busy", row.Status, err)
			}

			// AND ITS END IS STILL HEARD.
			s.plane.mu.Lock()
			s.plane.runnerBusy = false
			s.plane.mu.Unlock()
			completed := fakeactions.JobFields{RunnerID: 99, RunnerName: names[0], Result: "succeeded"}
			s.plane.queue(fakeactions.StatisticsJSON(0, 0),
				completed.Apply(fakeactions.JobJSON("JobCompleted", requestID, "push", testTier)))
			next.awaitGone(t)
			stopNext()
		})
	}
}

func awaitTrue(t *testing.T, failure string, ready func() bool) {
	t.Helper()

	for deadline := time.Now().Add(30 * time.Second); !ready(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(failure)
		}
	}
}
