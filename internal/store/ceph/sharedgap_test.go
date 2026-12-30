package ceph

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A SITE IN SIMULATION: several nodes' clients of one pool in a synctest bubble, whose clock moves
// only as they wait. It shows orders of holds a cluster seldom gives, and its limits are that a
// removal takes a second and every other command a fixed time, no Ceph answers, no node is short of
// CPU, and which of two that wait for one instant goes first is the scheduler's, so a limit below
// is a third or so past the longest of 40 runs (2026-12-29). In the same scenarios the rule before
// (holds of five seconds, everybody asking alike) had a job wait up to 41 s behind two sweeps and
// 138 s behind pressure and a sweep.

// siteOf is a pool with n superseded generations of one key, and a client of it a node, each with a
// line of its own, whose lock commands take command and whose removals take removal.
func siteOf(t *testing.T, nodes, n int, removal, command time.Duration) (*cacheFake, []*Client, func(node int) int) {
	t.Helper()

	const key = "acme/api/go"
	now := time.Now().UTC()
	f := newCacheFake()
	run := slowStore(f, removal, command)
	var (
		mu    sync.Mutex
		taken = make([]int, nodes)
	)
	clients := make([]*Client, nodes)
	for node := range clients {
		clients[node] = evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
			out, err := run(ctx, bin, args)
			if err == nil && removesGeneration(args) {
				mu.Lock()
				taken[node]++
				mu.Unlock()
			}

			return out, err
		})
		clients[node].cacheLockRetry = cacheLockRetryDelay
	}
	record := func(handle string, used time.Time) cachePointer {
		return cachePointer{Key: key, Generation: handle, Handle: handle, UsedAt: used, RetentionHours: 7 * 24}
	}
	current := expiredGeneration(now, 'a')
	f.addVolume(current)
	setIndexRecord(t, f, clients[0], pointerKey(key), record(current, now))
	for i := range n {
		used := now.Add(-3*time.Hour + time.Duration(i)*time.Second)
		handle := expiredGeneration(used, 'b')
		f.addVolume(handle)
		f.metadata[handle] = map[string]string{cacheMetaPrefix + "used_at": used.Format(time.RFC3339Nano)}
		setIndexRecord(t, f, clients[0], generationKey(key, handle), record(handle, used))
	}

	return f, clients, func(node int) int {
		mu.Lock()
		defer mu.Unlock()

		return taken[node]
	}
}

// jobsAt has a job of c take the lock every so often until ctx ends, and returns its waits, the one
// ctx ended among them as long as it had lasted. A job waits a minute for its cache at most.
func jobsAt(ctx context.Context, t *testing.T, all *sync.WaitGroup, c *Client, every time.Duration) func() []time.Duration {
	t.Helper()

	var (
		mu    sync.Mutex
		waits []time.Duration
	)
	all.Go(func() {
		for sleepFor(ctx, every) {
			asked := time.Now()
			waited := time.Duration(-1)
			jobCtx, end := context.WithTimeout(ctx, time.Minute)
			err := c.withCacheLock(cloningFor(jobCtx, "a clone"), asked, func(time.Time) error {
				waited = time.Since(asked)
				time.Sleep(100 * time.Millisecond)

				return nil
			})
			end()
			if err != nil && ctx.Err() == nil {
				t.Errorf("clone: %v", err)
			}
			if waited < 0 {
				waited = time.Since(asked)
			}
			mu.Lock()
			waits = append(waits, waited)
			mu.Unlock()
		}
	})

	return func() []time.Duration {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(waits)
	}
}

// ended fails t where a pass ended by anything but its budget or its time.
func ended(t *testing.T, ctx context.Context, err error) {
	t.Helper()

	// ITS TIME CAN END WITH AN ASK IN HAND, which leaves the lock in doubt and is said; nothing else may.
	if errors.Is(err, ErrCacheLockMayBeHeld) &&
		(!errors.Is(err, errLockUndecided) || !errors.Is(err, context.DeadlineExceeded)) {
		t.Errorf("a pass left the lock in doubt: %v", err)
	}
	if spent, ok := errors.AsType[budgetSpentError](err); ok && spent != "" {
		return
	}
	if err != nil && ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a pass ended by %v", err)
	}
}

// BACKGROUND WORK SEES THE LOCK FREE FOR A WHOLE GAP before it asks: after it found it held, after its
// own last hold, twice that where it met another holder since, and no longer once it has waited its
// patience, though the lock is never free that long.
func TestBackgroundWorkAsksOnceTheLockStayedFree(t *testing.T) {
	t.Parallel()

	const command = 10 * time.Millisecond
	gap := evictionRoundGap(cacheLockRetryDelay)
	for name, tc := range map[string]struct {
		again, met bool
		// first is how long another node holds the lock as the work begins, and then it takes it every
		// so often, if it does.
		first, every time.Duration
		least, most  time.Duration
	}{
		"its first hold, with nobody there":  {most: gap / 2},
		"found held":                         {first: 3 * time.Second, least: 3*time.Second + gap, most: 3*time.Second + 2*gap},
		"after its own hold":                 {again: true, least: gap, most: 2 * gap},
		"after its own, having met another":  {again: true, met: true, least: 2 * gap, most: 3 * gap},
		"where the lock is never free a gap": {again: true, first: gap / 2, every: gap / 2, least: lockPatience, most: lockPatience + 5*time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				_, nodes, _ := siteOf(t, 2, 0, 0, command)
				ctx, stop := context.WithCancel(t.Context())
				var all sync.WaitGroup
				if tc.first > 0 {
					all.Go(func() {
						for once := true; ctx.Err() == nil && (once || tc.every > 0); once = false {
							if err := nodes[1].withCacheLock(cloningFor(ctx, "elsewhere"), time.Now(), func(time.Time) error {
								time.Sleep(tc.first)

								return nil
							}); err != nil && ctx.Err() == nil {
								t.Errorf("elsewhere: %v", err)
							}
							sleepFor(ctx, tc.every)
						}
					})
				}
				synctest.Wait()
				time.Sleep(2 * command)

				began := time.Now()
				nodes[0].metHolder.Store(tc.met)
				use := upkeepFor(ctx, "upkeep")
				if tc.again {
					use = lockAgain(use)
				}
				if err := nodes[0].withCacheLock(use, began, func(time.Time) error { return nil }); err != nil {
					t.Errorf("upkeep: %v", err)
				}
				took := time.Since(began)
				stop()
				all.Wait()
				if took < tc.least-10*command || took > tc.most {
					t.Errorf("it had the lock after %s, want %s to %s", took, tc.least, tc.most)
				}
			})
		})
	}
}

// WORK PAST ITS PATIENCE GETS A LOCK ANOTHER NODE TAKES IN STEP WITH ITS ASKING: free for 200 ms of
// every 550, which is what an ask of 150 ms commands and a fixed 250 ms pause comes to. At that
// fixed pace four of the eleven phases never had it in a minute.
func TestBackgroundWorkIsNeverInStepWithTheJobs(t *testing.T) {
	t.Parallel()

	const command = 150 * time.Millisecond
	for phase := time.Duration(0); phase < 550*time.Millisecond; phase += 50 * time.Millisecond {
		t.Run(phase.String(), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				_, nodes, _ := siteOf(t, 2, 0, 0, command)
				ctx, stop := context.WithTimeout(t.Context(), time.Minute)
				defer stop()
				var all sync.WaitGroup
				all.Go(func() {
					for ctx.Err() == nil {
						if err := nodes[1].withCacheLock(cloningFor(ctx, "elsewhere"), time.Now(), func(time.Time) error {
							time.Sleep(50 * time.Millisecond)

							return nil
						}); err != nil && ctx.Err() == nil {
							t.Errorf("elsewhere: %v", err)
						}
						sleepFor(ctx, 50*time.Millisecond)
					}
				})
				time.Sleep(200*time.Millisecond + phase)
				if err := nodes[0].withCacheLock(upkeepFor(ctx, "upkeep"), time.Now(), func(time.Time) error { return nil }); err != nil {
					t.Errorf("upkeep never had the lock: %v", err)
				}
				stop()
				all.Wait()
			})
		})
	}
}

// A LISTING THAT FAILS IS NOT A LOCK SEEN FREE, nor is a gap this process's own job used while the
// work waited in the line.
func TestAGapNotSeenWholeIsWatchedAgain(t *testing.T) {
	t.Parallel()

	gap := evictionRoundGap(cacheLockRetryDelay)
	// THE LOOK THAT FAILS IS THE SECOND, at half a gap, so the first that counts is at three quarters;
	// and one that is owed two gaps still is.
	for name, tc := range map[string]struct {
		met  bool
		want time.Duration
	}{
		"a listing failed":                     {want: gap + 3*gap/4},
		"a listing failed, having met another": {met: true, want: 2*gap + 3*gap/4},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f := newCacheFake()
				looks := 0
				c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
					if slices.Contains(args, "lock") && slices.Contains(args, "ls") {
						looks++
						if looks == 2 {
							return nil, errors.New("rbd: no answer")
						}
					}

					return f.run(ctx, bin, args)
				})
				c.cacheLockRetry = cacheLockRetryDelay
				c.metHolder.Store(tc.met)
				began := time.Now()
				if err := c.withCacheLock(lockAgain(upkeepFor(t.Context(), "upkeep")), began, func(time.Time) error { return nil }); err != nil {
					t.Fatal(err)
				}
				if took := time.Since(began); took < tc.want || took > tc.want+gap/2 {
					t.Errorf("it had the lock after %s, want %s", took, tc.want)
				}
			})
		})
	}
	t.Run("no listing answered", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			f := newCacheFake()
			c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
				if slices.Contains(args, "lock") && slices.Contains(args, "ls") {
					return nil, errors.New("rbd: no answer")
				}

				return f.run(ctx, bin, args)
			})
			c.cacheLockRetry = cacheLockRetryDelay
			ctx, stop := context.WithTimeout(t.Context(), 3*gap)
			defer stop()
			err := c.withCacheLock(lockAgain(upkeepFor(ctx, "upkeep")), time.Now(), func(time.Time) error { return nil })
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "rbd: no answer") {
				t.Errorf("it gave up with %v, want its deadline and why the lock could not be read", err)
			}
		})
	})
	for name, at := range map[string]time.Duration{
		// ITS ASK IS IN HAND as the work sees the lock free for the last time.
		"this process's job used it": gap - 20*time.Millisecond,
		// IT COMES AND GOES between two looks.
		"this process's job used it between two looks": gap/2 + 210*time.Millisecond,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f := newCacheFake()
				c := evictingClient(t, f, slowStore(f, 0, 100*time.Millisecond))
				c.cacheLockRetry = cacheLockRetryDelay
				began := time.Now()
				var freed time.Time
				var all sync.WaitGroup
				all.Go(func() {
					time.Sleep(at)
					if err := c.withCacheLock(cloningFor(t.Context(), "a clone"), time.Now(), func(time.Time) error { return nil }); err != nil {
						t.Error(err)
					}
					freed = time.Now()
				})
				var got time.Time
				if err := c.withCacheLock(lockAgain(upkeepFor(t.Context(), "upkeep")), began, func(time.Time) error {
					got = time.Now()

					return nil
				}); err != nil {
					t.Fatal(err)
				}
				all.Wait()
				if freed.IsZero() || got.Before(freed.Add(gap)) {
					t.Errorf("it had the lock %s after the job let it go, want a whole gap", got.Sub(freed))
				}
			})
		})
	}
}

// TWO NODES' SWEEPS LEAVE THEIR GAPS TO A JOB ON A THIRD, not to each other, and share the lock
// between them.
func TestTwoSweepsLeaveTheLockToAJobElsewhere(t *testing.T) {
	t.Parallel()

	for _, command := range []time.Duration{50 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond} {
		t.Run(command.String(), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				_, nodes, taken := siteOf(t, 3, 400, time.Second, command)
				ctx, stop := context.WithCancel(t.Context())
				var jobs, sweeps sync.WaitGroup
				waits := jobsAt(ctx, t, &jobs, nodes[2], 2*time.Second)
				for _, node := range nodes[:2] {
					sweeps.Go(func() { ended(t, ctx, node.EvictSuperseded(ctx)) })
				}
				sweeps.Wait()
				stop()
				jobs.Wait()

				all := waits()
				t.Logf("%d waits, the longest %s; the sweeps took %d and %d", len(all), slices.Max(all), taken(0), taken(1))
				if longest := slices.Max(all); longest > 7*time.Second {
					t.Errorf("a job elsewhere waited %s", longest)
				}
				if a, b := taken(0), taken(1); min(a, b) < 40 || max(a, b) > 2*min(a, b) {
					t.Errorf("the sweeps took %d and %d, want both to go on", a, b)
				}
			})
		})
	}
}

// PRESSURE IS NOT STARVED by another node's sweep, or by jobs that hardly leave the lock free.
func TestPressureGoesOnBesideASweepAndJobs(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		sweep bool
		full  float64
		jobs  int
		least int
		most  time.Duration
	}{
		"beside another node's sweep": {sweep: true, least: 40},
		"beside three nodes of jobs":  {jobs: 3, least: 20, most: 4 * time.Second},
		"beside both":                 {sweep: true, jobs: 3, least: 20, most: 7 * time.Second},
		// LONG HOLDS CLEAR FASTER, and a job still has its turn. It can lose the gap after a hold to
		// another job or to the sweep, and did up to three times in a row: four holds is the bound.
		"nearly full, beside three nodes of jobs": {full: 0.9, jobs: 3, least: 60, most: 4 * evictionHoldLimit},
		"nearly full, beside both":                {full: 0.9, sweep: true, jobs: 3, least: 40, most: 4 * evictionHoldLimit},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f, nodes, taken := siteOf(t, 5, 600, time.Second, 100*time.Millisecond)
				f.dfAnswer = func() string {
					return fmt.Sprintf(`{"pools":[{"name":"billet-cache","stats":{"percent_used":%v}}]}`, cmp.Or(tc.full, 0.76))
				}
				for i := range 200 {
					handle := expiredGeneration(time.Now().Add(-100*time.Hour+time.Duration(i)*time.Second), 'c')
					key := fmt.Sprintf("acme/api/k%03d", i)
					used := time.Now().UTC().Add(-90 * time.Hour)
					f.addVolume(handle)
					f.metadata[handle] = map[string]string{cacheMetaPrefix + "used_at": used.Format(time.RFC3339Nano)}
					record := cachePointer{Key: key, Generation: handle, Handle: handle, UsedAt: used, RetentionHours: 7 * 24}
					setIndexRecord(t, f, nodes[0], pointerKey(key), record)
					setIndexRecord(t, f, nodes[0], generationKey(key, handle), record)
				}
				ctx, stop := context.WithTimeout(t.Context(), 5*time.Minute)
				defer stop()
				var all sync.WaitGroup
				var waits []func() []time.Duration
				for i := range tc.jobs {
					waits = append(waits, jobsAt(ctx, t, &all, nodes[2+i], 2*time.Second))
				}
				if tc.sweep {
					all.Go(func() { ended(t, ctx, nodes[1].EvictSuperseded(ctx)) })
				}
				all.Go(func() {
					for ctx.Err() == nil {
						_, err := nodes[0].EvictUnderPressure(ctx)
						ended(t, ctx, err)
					}
				})
				all.Wait()

				longest := time.Duration(0)
				for _, of := range waits {
					longest = max(longest, slices.Max(of()))
				}
				t.Logf("in five minutes pressure took %d and the sweep %d; the longest a job waited was %s",
					taken(0), taken(1), longest)
				if longest > tc.most {
					t.Errorf("a job waited %s, want %s at most", longest, tc.most)
				}
				if tc.sweep && taken(1) < 5 {
					t.Errorf("the sweep beside it took %d, want it to go on", taken(1))
				}
				if taken(0) < tc.least {
					t.Errorf("pressure took %d in five minutes, want %d at least", taken(0), tc.least)
				}
			})
		})
	}
}

// THREE NODES THAT EACH SWEEP AND RUN JOBS, the largest site known when this was written
// (2026-12-29): the job's own node is one of those that sweep.
func TestThreeSweepingNodesLeaveTheLockToTheirJobs(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		_, nodes, taken := siteOf(t, 3, 600, time.Second, 200*time.Millisecond)
		ctx, stop := context.WithCancel(t.Context())
		var jobs, sweeps sync.WaitGroup
		var waits []func() []time.Duration
		for _, node := range nodes {
			waits = append(waits, jobsAt(ctx, t, &jobs, node, 2*time.Second))
			sweeps.Go(func() { ended(t, ctx, node.EvictSuperseded(ctx)) })
		}
		sweeps.Wait()
		stop()
		jobs.Wait()

		for i, of := range waits {
			longest := slices.Max(of())
			t.Logf("node %d: the longest of %d waits %s, its sweep took %d", i, len(of()), longest, taken(i))
			if longest > 12*time.Second {
				t.Errorf("a job on node %d waited %s", i, longest)
			}
			if taken(i) < 15 {
				t.Errorf("node %d's sweep took %d, want it to go on", i, taken(i))
			}
		}
	})
}
