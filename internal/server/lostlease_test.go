package server

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
)

// A RUNNING JOB OUTLIVES ITS LEASE. A lease is lost by a ledger that stopped answering,
// or by a clock or a host that stood still past the TTL, and neither says anything about
// the job. GitHub is asked first, by the runner the lease names, and its refusal keeps
// the compute; only a removal it carries out ends it.
func TestALostLeaseDoesNotEndAJobGitHubStillRuns(t *testing.T) {
	t.Parallel()

	const ttl = 300 * time.Millisecond

	for name, lose := range map[string]func(*testing.T, *Listener, *alloc.Allocator){
		"the reaper took it": func(t *testing.T, l *Listener, a *alloc.Allocator) {
			t.Helper()
			time.Sleep(2 * ttl)

			if _, err := a.Reap(t.Context()); err != nil {
				t.Fatalf("reap: %v", err)
			}

			l.mu.Lock()
			defer l.mu.Unlock()
			l.heartbeatHeld(t.Context())
		},
		"the ledger stopped answering": func(t *testing.T, l *Listener, _ *alloc.Allocator) {
			t.Helper()
			time.Sleep(2 * ttl)

			unanswered, cancel := context.WithCancel(t.Context())
			cancel()

			l.mu.Lock()
			defer l.mu.Unlock()
			l.heartbeatHeld(unanswered)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				tiers := []config.Tier{tier("billet-4vcpu-a")}
				a := newAllocator(t, alloc.Limits{MaxVCPU: 8, MaxMemory: 64 * config.GiB}, tiers,
					alloc.WithLeaseTTL(ttl))

				var destroyed []int64
				runner := &fakeRunner{onDestroy: func(id int64) error {
					destroyed = append(destroyed, id)

					return nil
				}}
				registry := &fakeRunnerRegistry{busy: map[string]bool{}}

				l := NewListener(a, tiers[0].Label, &fakeSession{}, WithRunner(runner),
					WithRunnerRegistry(registry), WithCleanupRetryPacing(0, 0))

				lease := holdRunning(t, l, a, tiers[0].Label, 7)
				l.mu.Lock()
				l.confirmed[lease.ID] = time.Now()
				l.mu.Unlock()
				registry.busy[provider.InstanceName(lease.ID)] = true

				lose(t, l, a)

				l.mu.Lock()
				_, running := l.running[7]
				l.mu.Unlock()
				if running || cleanupCount(l) != 1 {
					t.Fatalf("running = %v, cleanups = %d; the lease was not lost, so this proves nothing",
						running, cleanupCount(l))
				}

				l.retryCleanup(t.Context())

				if len(destroyed) != 0 {
					t.Fatalf("destroyed %v while GitHub says the runner is running a job (asked of %q)",
						destroyed, registry.names)
				}
				if cleanupCount(l) != 1 {
					t.Fatal("the obligation went with nothing destroyed, so nothing asks again")
				}

				registry.busy[provider.InstanceName(lease.ID)] = false
				l.retryCleanup(t.Context())

				if !slices.Equal(destroyed, []int64{7}) || cleanupCount(l) != 0 {
					t.Errorf("destroyed %v with %d pending once GitHub removed the runner; want [7] and none",
						destroyed, cleanupCount(l))
				}
			})
		})
	}
}
