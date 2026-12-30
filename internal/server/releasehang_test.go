package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
)

// A RELEASE THAT WAITS ON A SILENT LEDGER ENDS NO OTHER JOB OF ITS TIER, for longer than every lease's
// time: whichever of the renewal and the reaper the ledger answers first, the running job keeps its
// machine and its room.
func TestAReleaseThatHangsEndsNoRunningJob(t *testing.T) {
	t.Parallel()

	for name, reaperFirst := range map[string]bool{"the renewal first": false, "the reaper first": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tiers := []config.Tier{tier("billet-4vcpu-a")}
			label := tiers[0].Label
			db := openState(t)
			// THE TEST MOVES THE LEASES' CLOCK, so nothing expires because the machine is busy.
			var ahead atomic.Int64
			a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 64 * config.GiB}, tiers, alloc.WithClock(func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }))
			if err != nil {
				t.Fatal(err)
			}
			registerDefaultHosts(t, a)

			var letGo func()
			hung := make(chan struct{})
			store := &beforeRelease{DB: db, then: func() {
				letGo = writerHeld(t, db)
				close(hung)
			}}
			runner := &journaledFailureRunner{allocator: a}
			var log bytes.Buffer
			names := map[int64]string{}
			// GITHUB WOULD ACCEPT ANY REMOVAL, so nothing but this listener keeps the running job's machine.
			l := NewListener(a, label, &fakeSession{}, WithRunner(runner), WithRunnerRegistry(&fakeRunnerRegistry{}),
				WithCleanupRetryPacing(0, 0), WithBackgroundLaunches(),
				WithLogger(slog.New(slog.NewTextHandler(&log, nil))))

			l.completionStore = store
			t.Cleanup(l.attempts.Wait)

			leases := map[int64]*alloc.Lease{}
			for request := int64(7); request <= 8; request++ {
				lease := holdRunning(t, l, a, label, request)
				leases[request], names[request] = lease, "billet-"+lease.ID
				if err := a.Bind(t.Context(), lease.ID, lease.Epoch, lease.TargetNode); err != nil {
					t.Fatal(err)
				}
				if err := a.Advance(t.Context(), lease.ID, lease.Epoch, alloc.PhaseLaunching); err != nil {
					t.Fatal(err)
				}
				if err := a.RegisterPoolRunner(t.Context(), alloc.PoolRunner{LeaseID: lease.ID, Tier: label,
					LaunchRequestID: request, RunnerID: 60 + request, RunnerName: names[request]}); err != nil {
					t.Fatal(err)
				}
				if _, err := a.StartPoolRunner(t.Context(), lease.ID, label, 60+request, names[request], request, 9,
					"J-"+names[request], alloc.JobIdentity{}); err != nil {
					t.Fatal(err)
				}
			}
			l.heartbeatPass(t.Context())

			// ONE JOB ENDS, and the ledger hangs with only its release left to write.
			if err := l.handle(t.Context(), &Message{MessageID: 5, Statistics: &Statistics{TotalAssignedJobs: 1},
				Completed: []dispatch.Job{{RequestID: 8, RunnerID: 68, RunnerName: names[8],
					JobID: "J-" + names[8], RunID: 9, Result: "succeeded"}}}); err != nil {
				t.Fatal(err)
			}
			l.retryCleanup(t.Context())
			<-hung

			releasing := func() bool {
				l.mu.Lock()
				defer l.mu.Unlock()

				return l.releaseOut(leases[8].ID)
			}
			waiting, end := context.WithTimeout(t.Context(), stuckAfter)
			defer end()
			waitUntil(waiting, t, "the release to be out", releasing)

			// THE RENEWALS HAVE THEIR TURN ALL THE WHILE, each within its own bound, though no write of
			// theirs lands either and every lease's time passes.
			past := 3 * a.LeaseTTL()
			ahead.Store(int64(past))
			l.mu.Lock()
			for id, last := range l.confirmed {
				l.confirmed[id] = last.Add(-past)
			}
			l.mu.Unlock()
			for range 3 {
				pass, end := context.WithTimeout(t.Context(), 100*time.Millisecond)
				l.heartbeatPass(pass)
				end()
			}
			if !releasing() {
				t.Error("the release was not out for all of the ledger's silence")
			}

			letGo()
			if reaperFirst {
				if _, err := a.Reap(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			l.heartbeatPass(t.Context())
			l.attempts.Wait()

			// EVERYTHING THAT COULD END A MACHINE HAS ITS TURN.
			for message := int64(6); message < 9; message++ {
				if _, err := a.Reap(t.Context()); err != nil {
					t.Fatal(err)
				}
				l.heartbeatPass(t.Context())
				if err := l.handle(t.Context(), &Message{MessageID: message,
					Statistics: &Statistics{TotalAssignedJobs: 0}}); err != nil {
					t.Fatal(err)
				}
				l.retryCleanup(t.Context())
				l.attempts.Wait()
			}

			if !slices.Equal(runner.destroyed, []int64{8}) {
				t.Errorf("machines ended: %v, want the finished job's alone\n%s", runner.destroyed, log.String())
			}
			if _, err := a.Lease(t.Context(), leases[8].ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
				t.Errorf("the finished job's lease: %v, want it over", err)
			}
			if got, err := a.HistoryOutcome(t.Context(), leases[8].ID); err != nil || got != string(alloc.PhaseDone) {
				t.Errorf("the finished job is on record as %q, %v", got, err)
			}
			want := alloc.PhaseLaunching
			if reaperFirst {
				want = alloc.PhaseQuarantine
			}
			if got, err := a.Lease(t.Context(), leases[7].ID); err != nil || got.Phase != want {
				t.Errorf("the running job's lease reads %+v, %v, want %s", got, err, want)
			}
			if usage, err := a.Usage(t.Context()); err != nil || usage.VCPU != 4 {
				t.Errorf("charged %+v, %v, want the running job's room", usage, err)
			}
		})
	}
}
