package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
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
				time.Sleep(lostCompletionWait)
				l.retryCleanup(t.Context())

				if !slices.Equal(destroyed, []int64{7}) || cleanupCount(l) != 0 {
					t.Errorf("destroyed %v with %d pending once GitHub removed the runner; want [7] and none",
						destroyed, cleanupCount(l))
				}
			})
		})
	}
}

// lostJob is a tier with room for one job, running it on a bound host with its runner
// registered and its start named, whose ledger has just stopped answering for longer
// than the lease lives.
type lostJob struct {
	db        *state.DB
	a         *alloc.Allocator
	l         *Listener
	lease     *alloc.Lease
	registry  *fakeRunnerRegistry
	name      string
	destroyed []int64
	// results are what GitHub said of the jobs whose compute was destroyed, in order, and
	// empty for a destroy that carried no result.
	results []string
}

func newLostJob(t *testing.T) *lostJob {
	t.Helper()

	tiers := []config.Tier{tier("billet-4vcpu-a")}
	f := &lostJob{db: openState(t), registry: &fakeRunnerRegistry{busy: map[string]bool{}}}

	a, err := alloc.New(f.db, alloc.Limits{MaxVCPU: tierVCPU, MaxMemory: 64 * config.GiB}, tiers,
		alloc.WithLeaseTTL(time.Minute))
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}
	registerDefaultHosts(t, a)
	f.a = a

	runner := &fakeRunner{onDestroy: func(id int64) error {
		f.destroyed, f.results = append(f.destroyed, id), append(f.results, "")

		return nil
	}, onDestroyCompleted: func(id int64, result string) error {
		f.destroyed, f.results = append(f.destroyed, id), append(f.results, result)

		return nil
	}}
	f.l = NewListener(a, tiers[0].Label, &fakeSession{}, WithCompletionStore(f.db), WithRunner(runner),
		WithRunnerRegistry(f.registry), WithCleanupRetryPacing(0, 0))

	f.lease = holdRunning(t, f.l, a, tiers[0].Label, 7)
	f.name = provider.InstanceName(f.lease.ID)
	if err := a.Bind(t.Context(), f.lease.ID, f.lease.Epoch, f.lease.TargetNode); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	for _, phase := range []alloc.Phase{alloc.PhaseLaunching, alloc.PhaseOnline} {
		if err := a.Advance(t.Context(), f.lease.ID, f.lease.Epoch, phase); err != nil {
			t.Fatalf("Advance to %s: %v", phase, err)
		}
	}
	if err := a.RegisterPoolRunner(t.Context(), alloc.PoolRunner{
		LeaseID: f.lease.ID, Tier: tiers[0].Label, LaunchRequestID: 7,
		RunnerName: f.name, RunnerID: 99, Status: alloc.PoolRunnerIdle,
	}); err != nil {
		t.Fatalf("RegisterPoolRunner: %v", err)
	}
	if _, err := a.StartPoolRunner(t.Context(), f.lease.ID, tiers[0].Label, 99, f.name, 7, 70, "job-7",
		alloc.JobIdentity{}); err != nil {
		t.Fatalf("StartPoolRunner: %v", err)
	}
	f.registry.busy[f.name] = true

	f.l.mu.Lock()
	f.l.confirmed[f.lease.ID] = time.Now()
	f.l.mu.Unlock()
	time.Sleep(2 * time.Minute)

	unanswered, cancel := context.WithCancel(t.Context())
	cancel()
	f.l.mu.Lock()
	f.l.heartbeatHeld(unanswered)
	_, running := f.l.running[7]
	f.l.mu.Unlock()
	if running || cleanupCount(f.l) != 1 {
		t.Fatalf("running = %v, cleanups = %d; the lease was not lost", running, cleanupCount(f.l))
	}

	return f
}

func (f *lostJob) row(t *testing.T) string {
	t.Helper()

	row, err := f.a.PoolRunnerByLease(t.Context(), f.lease.ID)
	if err != nil {
		t.Fatalf("PoolRunnerByLease: %v", err)
	}

	return row.Status
}

// ONLY GITHUB'S REMOVAL LETS THE TEARDOWN GO ON. An answer that did not come, and a ledger
// that cannot say which runner it was, are could-not-tell, and keep the job as "busy" does.
func TestALostLeaseKeepsItsJobWhenNobodyCanTell(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostJob(t)

		f.registry.busy[f.name] = false
		f.registry.err = errors.New("GitHub did not answer")
		f.l.retryCleanup(t.Context())
		if len(f.destroyed) != 0 || cleanupCount(f.l) != 1 {
			t.Fatalf("destroyed %v, %d pending, with no answer from GitHub", f.destroyed, cleanupCount(f.l))
		}

		away, cancel := context.WithCancel(t.Context())
		cancel()
		f.registry.err = nil
		asked := len(f.registry.names)
		f.l.retryCleanup(away)
		if len(f.destroyed) != 0 || cleanupCount(f.l) != 1 || len(f.registry.names) != asked {
			t.Fatalf("destroyed %v, %d pending, asked %d times, with the ledger unread",
				f.destroyed, cleanupCount(f.l), len(f.registry.names)-asked)
		}
		if got := f.row(t); got != alloc.PoolRunnerBusy {
			t.Errorf("the runner is recorded %q while its job runs, want busy", got)
		}
	})
}

// THE ROOM STAYS THE JOB'S. Before the reaper it is the open lease that is charged, after
// it the quarantined one, and no other job is placed there until the job has ended, which
// settles once and is recorded as GitHub reported it.
func TestALostLeasesRoomIsHeldUntilItsJobEnds(t *testing.T) {
	t.Parallel()

	// removed is whether the retry finds the runner gone before the completion is read.
	for name, removed := range map[string]bool{
		"the completion comes first": false, "the retry finds the runner gone first": true,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f := newLostJob(t)

				noRoom := func(when string) {
					t.Helper()
					if lease, err := f.a.Reserve(t.Context(), f.l.tier); !errors.Is(err, alloc.ErrNoCapacity) {
						t.Fatalf("%s, Reserve = %+v, %v; the job's room was sold", when, lease, err)
					}
				}

				noRoom("with the ledger back and the lease expired")
				if _, err := f.a.Reap(t.Context()); err != nil {
					t.Fatalf("Reap: %v", err)
				}
				held, err := f.a.Lease(t.Context(), f.lease.ID)
				if err != nil || held.Phase != alloc.PhaseQuarantine {
					t.Fatalf("lease = %+v, %v; want it quarantined", held, err)
				}
				noRoom("once reaped")
				f.l.retryCleanup(t.Context())
				noRoom("after a refused retry")

				f.registry.busy[f.name] = false
				if removed {
					f.l.retryCleanup(t.Context())
				}

				if err := f.l.handle(t.Context(), &Message{MessageID: 11, Completed: []dispatch.Job{{
					RequestID: 7, RunID: 70, JobID: "job-7", RunnerID: 99, RunnerName: f.name,
					Result: "succeeded"}}}); err != nil {
					t.Fatalf("the completion: %v", err)
				}
				f.l.retryCleanup(t.Context())

				if !slices.Equal(f.results, []string{"succeeded"}) {
					t.Errorf("the finished job's compute was destroyed with results %q; want once, with its result", f.results)
				}
				if cleanupCount(f.l) != 0 {
					t.Errorf("%d cleanups are left once the job ended", cleanupCount(f.l))
				}
				rec, err := f.a.Job(t.Context(), f.lease.ID)
				if err != nil || rec.Result != "succeeded" || rec.Conclusion != string(alloc.PhaseDone) {
					t.Errorf("the job is recorded as result %q, conclusion %q, %v; want succeeded and done",
						rec.Result, rec.Conclusion, err)
				}
				if _, err := f.a.Reserve(t.Context(), f.l.tier); err != nil {
					t.Errorf("the ended job's room did not come back: %v", err)
				}
			})
		})
	}
}

// hangingRegistry answers each removal after a minute, as a client's timeout does, except
// the finished runner's, which is gone.
type hangingRegistry struct {
	mu       sync.Mutex
	finished string
	out, max int
	asked    map[string]int
}

func (r *hangingRegistry) RemoveRunner(_ context.Context, _ int64, name string) error {
	if name == r.finished {
		return nil
	}

	r.mu.Lock()
	if r.asked == nil {
		r.asked = map[string]int{}
	}
	r.asked[name]++
	r.out++
	r.max = max(r.max, r.out)
	r.mu.Unlock()

	time.Sleep(time.Minute)

	r.mu.Lock()
	r.out--
	r.mu.Unlock()

	return errors.New("GitHub did not answer")
}

// EVERY RUNNING JOB LOSES ITS LEASE AT ONCE, which is the ordinary form of a ledger away.
// The retries are paced, and with GitHub hanging on each, a job that did finish is torn
// down without waiting for any of them.
func TestManyLostLeasesDoNotHoldUpAFinishedJob(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const lost = 40

		tiers := []config.Tier{tier("billet-4vcpu-a")}
		a := newAllocator(t, alloc.Limits{MaxVCPU: 8, MaxMemory: 64 * config.GiB}, tiers)
		registry := &hangingRegistry{finished: "billet-finished"}

		var mu sync.Mutex
		var destroyed []int64
		runner := &fakeRunner{onDestroy: func(id int64) error {
			mu.Lock()
			defer mu.Unlock()
			destroyed = append(destroyed, id)

			return nil
		}}
		l := NewListener(a, tiers[0].Label, &fakeSession{}, WithRunner(runner),
			WithRunnerRegistry(registry), WithBackgroundLaunches())

		l.mu.Lock()
		l.cleanup = map[int64]*pendingCleanup{}
		for id := int64(1); id <= lost; id++ {
			l.cleanup[id] = &pendingCleanup{job: dispatch.Job{RequestID: id},
				lost: &alloc.Lease{ID: fmt.Sprintf("lost%d", id)}}
		}
		l.mu.Unlock()

		ctx, cancel := context.WithCancel(t.Context())
		var loop sync.WaitGroup
		loop.Go(func() { l.cleanupLoop(ctx) })
		defer func() { cancel(); loop.Wait() }()

		l.wakeCleanup()
		time.Sleep(time.Second)

		l.mu.Lock()
		l.cleanup[100] = &pendingCleanup{job: dispatch.Job{RequestID: 100,
			RunnerName: registry.finished, Result: "succeeded"}}
		l.mu.Unlock()
		l.wakeCleanup()
		time.Sleep(time.Second)

		mu.Lock()
		if !slices.Equal(destroyed, []int64{100}) {
			t.Errorf("destroyed %v two seconds in; want the finished job's alone", destroyed)
		}
		mu.Unlock()

		// EACH IS ASKED, AND ASKED AGAIN LATER, never all at once.
		time.Sleep(30 * time.Minute)
		registry.mu.Lock()
		defer registry.mu.Unlock()
		if registry.max > lostConcurrency {
			t.Errorf("%d removals were out at once, want at most %d", registry.max, lostConcurrency)
		}
		if len(registry.asked) != lost {
			t.Errorf("GitHub was asked about %d of %d jobs", len(registry.asked), lost)
		}
		for name, asked := range registry.asked {
			if asked < 2 || asked > 10 {
				t.Errorf("GitHub was asked %d times about %s in half an hour", asked, name)
			}
		}
	})
}

// A RUNNER GONE WITH NO COMPLETION is destroyed once the wait for one is over.
func TestALostJobsMachineGoesWhenNoCompletionComes(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostJob(t)
		f.registry.busy[f.name] = false

		f.l.retryCleanup(t.Context())
		time.Sleep(lostCompletionWait - time.Second)
		f.l.retryCleanup(t.Context())
		if len(f.destroyed) != 0 || cleanupCount(f.l) != 1 {
			t.Fatalf("destroyed %v, %d pending, before the wait for its result was over", f.destroyed, cleanupCount(f.l))
		}

		time.Sleep(2 * time.Second)
		f.l.retryCleanup(t.Context())
		if !slices.Equal(f.destroyed, []int64{7}) {
			t.Errorf("destroyed %v after the wait, want the job's machine", f.destroyed)
		}
	})
}

// REFUSALS WHILE A JOB RUNS DO NOT DELAY ITS TEARDOWN ONCE IT ENDS, though each doubles the
// wait before GitHub is asked again.
func TestALostJobsCompletionDoesNotWaitOutTheRefusals(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostJob(t)
		f.l.retryFirst, f.l.retryMax = firstRetryEvery, maxRetryEvery
		f.l.backgroundLaunches = true

		ctx, cancel := context.WithCancel(t.Context())
		var loop sync.WaitGroup
		loop.Go(func() { f.l.cleanupLoop(ctx) })
		defer func() { cancel(); loop.Wait() }()

		time.Sleep(20 * time.Minute)
		synctest.Wait()
		f.l.mu.Lock()
		wait := f.l.cleanup[7].wait
		f.l.mu.Unlock()
		if wait != maxRetryEvery || len(f.destroyed) != 0 {
			t.Fatalf("wait = %s, destroyed %v; the refusals did not back off", wait, f.destroyed)
		}

		f.registry.busy[f.name] = false
		if err := f.l.handle(t.Context(), &Message{MessageID: 11, Completed: []dispatch.Job{{
			RequestID: 7, RunID: 70, JobID: "job-7", RunnerID: 99, RunnerName: f.name,
			Result: "succeeded"}}}); err != nil {
			t.Fatalf("the completion: %v", err)
		}
		time.Sleep(time.Second)
		synctest.Wait()

		if !slices.Equal(f.results, []string{"succeeded"}) || cleanupCount(f.l) != 0 {
			t.Errorf("a second after the completion, destroyed with %q and %d pending; want it settled",
				f.results, cleanupCount(f.l))
		}
	})
}

// A LOST LEASE WHOSE LAUNCH IS STILL OUT IS LEFT TO IT: its runner may not be registered
// yet, and GitHub knowing no such runner would read as a runner gone. A launch that then
// returns is asked about, and a refusal leaves an obligation behind.
func TestALostLeaseIsNotJudgedWhileItsLaunchIsOut(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostJob(t)
		f.l.mu.Lock()
		f.l.flights = map[string]*launchFlight{f.lease.ID: {leaseID: f.lease.ID}}
		f.l.mu.Unlock()

		f.l.retryCleanup(t.Context())
		if len(f.registry.names) != 0 || len(f.destroyed) != 0 {
			t.Fatalf("asked GitHub of %v and destroyed %v while the launch was out", f.registry.names, f.destroyed)
		}

		f.l.mu.Lock()
		delete(f.l.cleanup, 7)
		f.l.mu.Unlock()
		if _, err := f.l.launchSettled(t.Context(), f.lease, dispatch.Job{RequestID: 7}, nil); err != nil {
			t.Fatalf("launchSettled: %v", err)
		}
		f.l.mu.Lock()
		delete(f.l.flights, f.lease.ID)
		entry := f.l.cleanup[7]
		f.l.mu.Unlock()
		if len(f.destroyed) != 0 || entry == nil || entry.lost == nil {
			t.Errorf("destroyed %v, entry %+v; a launched runner GitHub calls busy was not kept", f.destroyed, entry)
		}
	})
}

// A STOP LEAVES A LOST JOB TO ITS HOST, as it leaves a running one, and asks GitHub nothing.
func TestAShutdownLeavesALostJobRunning(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostJob(t)
		f.registry.busy[f.name] = false

		f.l.destroyAll(t.Context(), false, nil)
		if len(f.destroyed) != 0 || len(f.registry.names) != 0 {
			t.Errorf("a shutdown destroyed %v and asked GitHub of %v", f.destroyed, f.registry.names)
		}
	})
}

// A RETRY THAT BEGINS WHILE THE COMPLETION IS BEING TAKEN IN carries no result, though the
// lease is back in hand by then. It leaves the machine for the completion to end.
func TestALostJobsRetryDoesNotOutrunItsCompletion(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostJob(t)
		f.registry.busy[f.name] = false

		f.l.mu.Lock()
		f.l.running[7] = f.lease
		f.l.mu.Unlock()
		f.l.retryCleanup(t.Context())
		if len(f.destroyed) != 0 {
			t.Fatalf("destroyed %v with results %q before the completion was read", f.destroyed, f.results)
		}
	})
}

// AN OPERATOR'S FORCE DOES NOT WAIT for a result once GitHub has removed the runner, and a
// stop takes a machine whose runner is already gone, since nothing else would.
func TestALostJobsMachineWaitsForNoForceOrStop(t *testing.T) {
	t.Parallel()

	for name, force := range map[string]bool{"a force": true, "a stop": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f := newLostJob(t)
				f.registry.busy[f.name] = false
				if !force {
					f.l.retryCleanup(t.Context())
				}

				done := f.l.destroyAll(t.Context(), force, nil)
				if !done[7] || !slices.Equal(f.destroyed, []int64{7}) {
					t.Errorf("done %v, destroyed %v; want the machine gone", done, f.destroyed)
				}
			})
		})
	}
}

// A FORCE ASKS GITHUB ABOUT A LOST JOB TOO, by the runner its lost lease names, and a
// refusal keeps the machine.
func TestAForceDoesNotEndALostJobGitHubStillRuns(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostJob(t)

		done := f.l.destroyAll(t.Context(), true, nil)
		if done[7] || len(f.destroyed) != 0 || !slices.Contains(f.registry.names, f.name) {
			t.Errorf("done %v, destroyed %v, asked of %v; want GitHub asked and the job kept",
				done, f.destroyed, f.registry.names)
		}
	})
}

// hookRegistry runs a hook inside each removal, given how many came before it, and answers
// what the hook does.
type hookRegistry struct {
	asked int
	hook  func(ctx context.Context, asked int) error
}

func (r *hookRegistry) RemoveRunner(ctx context.Context, _ int64, _ string) error {
	r.asked++

	return r.hook(ctx, r.asked-1)
}

// finished is the lost job's completion as GitHub sends it.
func (f *lostJob) finished() dispatch.Job {
	return dispatch.Job{RequestID: 7, RunID: 70, JobID: "job-7", RunnerID: 99, RunnerName: f.name,
		Result: "succeeded"}
}

// WHAT ELSE COULD END A LOST JOB'S MACHINE leaves it to the cleanup, which waits for the
// result: a launch that returns after the lease went, and the recheck of a member whose
// job never named itself.
func TestALostJobsMachineIsLeftToItsCleanup(t *testing.T) {
	t.Parallel()

	for name, end := range map[string]func(*testing.T, *lostJob){
		"its launch returns": func(t *testing.T, f *lostJob) {
			t.Helper()
			if _, err := f.l.launchSettled(t.Context(), f.lease, dispatch.Job{RequestID: 7}, nil); err != nil {
				t.Fatalf("launchSettled: %v", err)
			}
		},
		"its member is rechecked": func(t *testing.T, f *lostJob) {
			t.Helper()
			f.l.mu.Lock()
			f.l.reinstated = map[string]time.Time{f.lease.ID: f.l.clock().Add(-2 * reinstatedRecheck)}
			f.l.mu.Unlock()
			f.l.recheckReinstated(t.Context(), []alloc.PoolRunner{{LeaseID: f.lease.ID, Tier: f.l.tier,
				LaunchRequestID: 7, RunnerID: 99, RunnerName: f.name, Status: alloc.PoolRunnerBusy}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f := newLostJob(t)
				f.registry.busy[f.name] = false

				end(t, f)
				if len(f.destroyed) != 0 || cleanupCount(f.l) != 1 {
					t.Errorf("destroyed %v with results %q, %d pending; want it left to the cleanup",
						f.destroyed, f.results, cleanupCount(f.l))
				}
			})
		})
	}
}

// A COMPLETION IN HAND STARTS THE WAIT AGAIN. A retry that runs while it is being taken in,
// the wait for it long over, leaves the machine to the destroy that carries the result.
func TestALostJobsWaitRestartsWithItsCompletionInHand(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostJob(t)
		f.l.backgroundLaunches = true
		f.l.registry = &hookRegistry{hook: func(ctx context.Context, asked int) error {
			// The second is the completion's own.
			if asked == 1 {
				f.l.attempt(ctx, dispatch.Job{RequestID: 7})
			}

			return nil
		}}

		f.l.attempt(t.Context(), dispatch.Job{RequestID: 7})
		time.Sleep(2 * lostCompletionWait)
		if err := f.l.handle(t.Context(), &Message{MessageID: 11, Completed: []dispatch.Job{f.finished()}}); err != nil {
			t.Fatalf("the completion: %v", err)
		}
		f.l.retryCleanup(t.Context())
		f.l.attempts.Wait()

		if !slices.Equal(f.results, []string{"succeeded"}) {
			t.Errorf("destroyed with results %q; want once, with the job's", f.results)
		}
	})
}

// A RESULT THAT COMES WHILE A RETRY IS OUT is acted on when the retry returns, and does not
// take over the wait that retry earned.
func TestALostJobsResultIsNotHeldBackByTheRetryItMet(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]error{
		"which GitHub answered": nil, "which GitHub did not": errors.New("GitHub did not answer"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f := newLostJob(t)
				f.l.retryFirst, f.l.retryMax = firstRetryEvery, maxRetryEvery
				f.l.backgroundLaunches = true
				f.l.registry = &hookRegistry{hook: func(_ context.Context, asked int) error {
					if asked > 0 {
						return nil
					}
					f.l.mu.Lock()
					f.l.cleanup[7].conclude(f.finished())
					f.l.mu.Unlock()

					return answer
				}}

				ctx, cancel := context.WithCancel(t.Context())
				var loop sync.WaitGroup
				loop.Go(func() { f.l.cleanupLoop(ctx) })
				defer func() { cancel(); loop.Wait() }()

				f.l.wakeCleanup()
				time.Sleep(time.Millisecond)
				synctest.Wait()
				if !slices.Equal(f.results, []string{"succeeded"}) {
					t.Errorf("destroyed with results %q as the retry returned; want the job's", f.results)
				}
			})
		})
	}
}

// GITHUB IS ASKED ONE THING AT A TIME, so a lost lease's question that hangs is given up,
// and what a finished runner's removal waits for is one of them, however many there are.
func TestALostLeasesQuestionDoesNotHoldUpAFinishedRunner(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		tiers := []config.Tier{tier("billet-4vcpu-a")}
		a := newAllocator(t, alloc.Limits{MaxVCPU: 8, MaxMemory: 64 * config.GiB}, tiers)

		// The scale-set client's lock, which it takes with no regard for the caller's context.
		client := make(chan struct{}, 1)
		registry := removerFunc(func(ctx context.Context, name string) error {
			if name == provider.InstanceName("finished") {
				// Looked up, then removed.
				for range 2 {
					client <- struct{}{}
					<-client
				}

				return nil
			}

			client <- struct{}{}
			defer func() { <-client }()

			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Minute):
			}

			return errors.New("GitHub did not answer")
		})
		l := NewListener(a, tiers[0].Label, &fakeSession{}, WithRunner(&fakeRunner{}),
			WithRunnerRegistry(registry), WithBackgroundLaunches())

		l.mu.Lock()
		l.cleanup = map[int64]*pendingCleanup{}
		for id := int64(1); id <= 40; id++ {
			l.cleanup[id] = &pendingCleanup{job: dispatch.Job{RequestID: id},
				lost: &alloc.Lease{ID: fmt.Sprintf("lost%d", id)}}
		}
		l.running[100] = &alloc.Lease{ID: "finished"}
		l.mu.Unlock()

		ctx, cancel := context.WithCancel(t.Context())
		l.retryCleanup(ctx)
		defer func() { cancel(); l.attempts.Wait() }()
		synctest.Wait()

		began := time.Now()
		if !l.parkCompletion(t.Context(), dispatch.Job{RequestID: 100, Result: "succeeded",
			RunnerName: provider.InstanceName("finished")}) {
			t.Fatal("the finished job was not parked, so this proves nothing")
		}
		if took := time.Since(began); took > 2*lostRemovalTimeout {
			t.Errorf("a finished runner's removal waited %s behind lost leases, want at most %s",
				took, 2*lostRemovalTimeout)
		}
	})
}

type removerFunc func(ctx context.Context, name string) error

func (f removerFunc) RemoveRunner(ctx context.Context, _ int64, name string) error {
	return f(ctx, name)
}

// A COMPLETION THAT NAMES NO RUNNER is settled by the lost lease's, which GitHub is asked to
// remove: with nobody asked, the machine would go on a proof nobody gave.
func TestALostJobsCompletionWithNoRunnerStillAsksGitHub(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostJob(t)
		f.l.backgroundLaunches = true
		completion := f.finished()
		completion.RunnerID, completion.RunnerName = 0, ""

		if err := f.l.handle(t.Context(), &Message{MessageID: 11, Completed: []dispatch.Job{completion}}); err != nil {
			t.Fatalf("the completion: %v", err)
		}
		f.l.retryCleanup(t.Context())
		f.l.attempts.Wait()
		if len(f.destroyed) != 0 || !slices.Contains(f.registry.names, f.name) {
			t.Fatalf("destroyed %v, asked of %q; want GitHub's refusal to keep it", f.destroyed, f.registry.names)
		}

		f.registry.busy[f.name] = false
		f.l.retryCleanup(t.Context())
		f.l.attempts.Wait()
		if !slices.Equal(f.results, []string{"succeeded"}) {
			t.Errorf("destroyed with results %q once GitHub removed it; want the job's", f.results)
		}
	})
}

// A DESTROY NAMES A REQUEST AND GITHUB ANSWERED FOR A LEASE. With another tier's lease open
// under the same request nothing says whose machine would go, so none does.
func TestALostJobsMachineIsKeptWhileItsRequestNamesTwoLeases(t *testing.T) {
	t.Parallel()

	tiers := []config.Tier{tier("billet-4vcpu-a"), tier("billet-4vcpu-b")}
	a := newAllocator(t, alloc.Limits{MaxVCPU: 8, MaxMemory: 64 * config.GiB}, tiers)

	var destroyed []int64
	runner := &fakeRunner{onDestroy: func(id int64) error {
		destroyed = append(destroyed, id)

		return nil
	}}
	l := NewListener(a, tiers[0].Label, &fakeSession{}, WithRunner(runner),
		WithRunnerRegistry(&fakeRunnerRegistry{}), WithCleanupRetryPacing(0, 0))

	lost := holdRunning(t, l, a, tiers[0].Label, 7)
	other, err := a.Reserve(t.Context(), tiers[1].Label)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if err := a.Assign(t.Context(), other.ID, other.Epoch, 7, 7); err != nil {
		t.Fatalf("Assign: %v", err)
	}
	l.mu.Lock()
	delete(l.running, 7)
	l.cleanup = map[int64]*pendingCleanup{7: {job: dispatch.Job{RequestID: 7}, lost: lost,
		gone: time.Now().Add(-2 * lostCompletionWait)}}
	l.mu.Unlock()

	l.retryCleanup(t.Context())
	if len(destroyed) != 0 || cleanupCount(l) != 1 {
		t.Fatalf("destroyed %v, %d pending, with two leases open for the request", destroyed, cleanupCount(l))
	}

	if err := a.Release(t.Context(), other.ID, other.Epoch, alloc.PhaseDone); err != nil {
		t.Fatalf("Release: %v", err)
	}
	l.retryCleanup(t.Context())
	if !slices.Equal(destroyed, []int64{7}) {
		t.Errorf("destroyed %v once the other lease ended, want the lost job's machine", destroyed)
	}
}

// HANDLING A COMPLETION CAN WAIT FOR ANOTHER RUNNER'S LAUNCH, for longer than the wait for a
// result. The machine is kept all the while, whichever way the completion names its job.
func TestALostJobsMachineIsKeptWhileItsCompletionWaitsItsTurn(t *testing.T) {
	t.Parallel()

	for name, nameless := range map[string]bool{"by its runner": false, "by its request": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f := newLostJob(t)
				f.registry.busy[f.name] = false
				f.l.retryCleanup(t.Context())

				out := &launchFlight{leaseID: "other", runnerName: "billet-other", done: make(chan struct{})}
				f.l.mu.Lock()
				f.l.flights = map[string]*launchFlight{"other": out}
				f.l.mu.Unlock()

				completion := f.finished()
				if nameless {
					completion.RunnerID, completion.RunnerName = 0, ""
				}
				handled := make(chan error, 1)
				go func() {
					handled <- f.l.handle(t.Context(), &Message{MessageID: 11, Completed: []dispatch.Job{completion,
						{RequestID: 8, RunnerName: "billet-other", Result: "succeeded"}}})
				}()
				time.Sleep(10 * lostCompletionWait)
				f.l.retryCleanup(t.Context())
				if len(f.destroyed) != 0 {
					t.Errorf("destroyed %v with results %q while the completion was in hand", f.destroyed, f.results)
				}

				close(out.done)
				if err := <-handled; err != nil {
					t.Fatalf("handle: %v", err)
				}
				f.l.retryCleanup(t.Context())
				if !slices.Contains(f.results, "succeeded") || slices.Contains(f.results, "") {
					t.Errorf("destroyed with results %q; want the job's", f.results)
				}
			})
		})
	}
}

// A COMPLETION THAT COULD NOT BE TAKEN IN leaves the wait to run again from there, and end.
func TestALostJobsWaitEndsWhenItsCompletionIsNotTakenIn(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newLostJob(t)
		f.registry.busy[f.name] = false
		f.l.retryCleanup(t.Context())
		time.Sleep(2 * lostCompletionWait)

		f.l.expectLostCompletions(f.finished())
		f.l.lostCompletionsHandled()
		f.l.retryCleanup(t.Context())
		if len(f.destroyed) != 0 {
			t.Fatalf("destroyed %v as the completion was put back, want a wait for its redelivery", f.destroyed)
		}
		time.Sleep(lostCompletionWait)
		f.l.retryCleanup(t.Context())
		if !slices.Equal(f.destroyed, []int64{7}) {
			t.Errorf("destroyed %v after that wait, want the job's machine", f.destroyed)
		}
	})
}
