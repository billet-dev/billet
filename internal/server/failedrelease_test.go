package server

import (
	"context"
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
)

// A LAUNCH THAT FAILED SETTLES NO OTHER LEASE'S RUNNER. GitHub hands one request out twice when a
// control plane stops before it acknowledges a message, so the second lease's launch is refused by the
// node still running the first. The ledger finds a runner by its request, and the first one's, marked
// retired, has its node end the machine under a running job.
func TestAFailedLaunchsReleaseLeavesAnotherLeasesRunnerAlone(t *testing.T) {
	const request, started = 7, 22

	for name, tc := range map[string]struct {
		again     func(*testing.T, *Listener)
		completed bool
		want      string
	}{
		"released by the cleanup loop": {
			again: func(t *testing.T, l *Listener) { t.Helper(); l.retryCleanup(t.Context()) },
			want:  alloc.PoolRunnerBusy,
		},
		"released by a stop": {
			again: func(t *testing.T, l *Listener) { t.Helper(); l.releaseAll(t.Context(), map[workID]bool{}) },
			want:  alloc.PoolRunnerBusy,
		},
		// A COMPLETION SETTLES THE RUNNER OF THE LEASE IT ENDED, never the other's its request names.
		"once the job completed": {
			again:     func(t *testing.T, l *Listener) { t.Helper(); l.retryCleanup(t.Context()) },
			completed: true,
			want:      alloc.PoolRunnerBusy,
		},
	} {
		t.Run(name, func(t *testing.T) {
			tiers := []config.Tier{tier("billet-4vcpu-a")}
			a := newAllocator(t, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, tiers)
			refuse := &fakeRunner{onLaunch: func(int64) error { return errors.New("already running") }}
			l := NewListener(a, tiers[0].Label, &fakeSession{}, WithRunner(refuse))

			first := holdRunning(t, l, a, tiers[0].Label, request)
			runner := provider.InstanceName(first.ID)
			if err := a.RegisterPoolRunner(t.Context(), alloc.PoolRunner{LeaseID: first.ID,
				Tier: tiers[0].Label, LaunchRequestID: request, RunnerID: 71, RunnerName: runner}); err != nil {
				t.Fatalf("RegisterPoolRunner: %v", err)
			}
			if _, err := a.StartPoolRunner(t.Context(), first.ID, tiers[0].Label, 71, runner,
				started, 202, "job", alloc.JobIdentity{}); err != nil {
				t.Fatalf("StartPoolRunner: %v", err)
			}

			// THE RESTARTED LISTENER knows nothing of the first, and the release does not land.
			second := holdPair(t, l, a, tiers[0].Label, request)
			failRelease(t, l, second, request)

			if tc.completed {
				l.mu.Lock()
				underNumber(l, request).job.Result = "Succeeded"
				l.mu.Unlock()
			}

			tc.again(t, l)

			if _, err := a.Lease(t.Context(), second.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
				t.Fatalf("the failed launch's lease: %v, want it released, or nothing was settled here", err)
			}
			binding, err := a.PoolRunnerByLease(t.Context(), first.ID)
			if err != nil {
				t.Fatalf("PoolRunnerByLease: %v", err)
			}
			if binding.Status != tc.want {
				t.Errorf("the first lease's runner is %s, want %s", binding.Status, tc.want)
			}
		})
	}
}

// holdPair is holdRunning for a request another open lease has, as an earlier release could
// leave the listener: the ledger gives no second lease a request now (#2717), so this one's
// row names another.
func holdPair(t *testing.T, l *Listener, a *alloc.Allocator, tier string, requestID int64) *alloc.Lease {
	t.Helper()

	lease := holdRunning(t, l, a, tier, requestID+1000)

	l.mu.Lock()
	delete(l.running, requestID+1000)
	l.running[requestID] = lease
	l.mu.Unlock()

	return lease
}

// failRelease fails lease's launch with a ledger that answers whether a runner is registered and
// takes no release, and proves the release is owed.
func failRelease(t *testing.T, l *Listener, lease *alloc.Lease, requestID int64) {
	t.Helper()

	// The question has a context of its own (releaseGrace), and the release has the caller's.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := l.launch(ctx, lease, dispatch.Job{RequestID: requestID, RunID: requestID}); err != nil {
		t.Fatalf("launch: %v", err)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	entry := underNumber(l, requestID)
	if entry == nil || !entry.releaseOnly || entry.lease == nil || entry.lease.ID != lease.ID {
		t.Fatalf("the failed launch owes %+v, want its own lease's release", entry)
	}
}
