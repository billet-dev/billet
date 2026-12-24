package ceph

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// THE LINE GOES BY CLASS, THEN BY ARRIVAL, until a turn has waited lockPatience.
func TestTheLockLineOrdersItsTurns(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		pause time.Duration
		want  []string
	}{
		"clones first, upkeep last": {pause: time.Second,
			want: []string{"clone 1", "clone 2", "publication", "eviction"}},
		"by arrival past the patience": {pause: lockPatience,
			want: []string{"eviction", "publication", "clone 1", "clone 2"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				var line lockLine
				first := line.enter("first", lockForJob)
				line.took(first)

				var (
					mu   sync.Mutex
					went []string
					all  sync.WaitGroup
				)
				queue := func(op string, class lockClass) {
					turn := line.enter(op, class)
					all.Go(func() {
						if err := line.wait(t.Context(), turn, nil, nil); err != nil {
							t.Errorf("%s: %v", op, err)
						}
						line.took(turn)
						mu.Lock()
						went = append(went, op)
						mu.Unlock()
						line.leave(turn)
					})
					time.Sleep(time.Millisecond)
				}
				queue("eviction", lockForUpkeep)
				queue("publication", lockForJob)
				queue("clone 1", lockForClone)
				queue("clone 2", lockForClone)

				time.Sleep(tc.pause)
				line.leave(first)
				all.Wait()

				if !slices.Equal(went, tc.want) {
					t.Errorf("went %v, want %v", went, tc.want)
				}
				if line.holding != nil || len(line.turns) != 0 {
					t.Error("the line is not empty after everyone left it")
				}
			})
		})
	}
}

// ONE THAT GIVES UP LEAVES THE LINE, and upkeep yields only to a job, and only where it
// had not itself waited past the patience.
func TestTheLockLineLetsGo(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var line lockLine
		upkeep := line.enter("upkeep", lockForUpkeep)
		gone := line.enter("gone", lockForClone)
		if ask, _ := line.mayAsk(upkeep); ask {
			t.Error("upkeep asks ahead of a clone")
		}
		time.Sleep(lockAskAlone)
		if ask, _ := line.mayAsk(upkeep); ask {
			t.Error("upkeep asks beside a clone where the line does not move")
		}
		line.took(upkeep)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := line.wait(ctx, gone, nil, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("wait = %v, want the cancellation", err)
		}
		if !line.yields() {
			t.Error("upkeep does not yield to a waiting clone")
		}
		line.leave(gone)
		more := line.enter("more upkeep", lockForUpkeep)
		if line.yields() {
			t.Error("upkeep yields to upkeep")
		}
		line.leave(upkeep)
		if ask, _ := line.mayAsk(more); !ask {
			t.Error("the last in the line does not ask")
		}
		if err := line.wait(ctx, more, nil, nil); !errors.Is(err, context.Canceled) {
			t.Errorf("wait = %v for one whose turn it is and whose time is up, want the cancellation", err)
		}
		time.Sleep(lockPatience)
		line.took(more)
		line.enter("clone", lockForClone)
		if line.yields() {
			t.Error("upkeep that waited past the patience yields its hold")
		}
		time.Sleep(lockPatience)
		if !line.yields() {
			t.Error("upkeep keeps its hold from a clone that has waited as long as it did")
		}
	})
}

// A LOCK WHOSE HOLDER DIED IS TAKEN OVER though no operation has the time to watch it
// after those ahead of it have tried: every one of them watches it.
func TestADeadHoldersLockIsRecoveredFromTheLine(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const every, bound = 20 * time.Second, 2 * time.Minute

		f := newCacheFake()
		// STALE A MINUTE FROM NOW, while operations go on arriving.
		stale := time.Now().Add(time.Minute)
		f.lockCookie = fmt.Sprintf("billet-import-deadhost-7-0123456789abcdef-%d",
			stale.Add(-CacheLockStaleAfter).Unix())
		c := evictingClient(t, f, slowStore(f, 0, 0))

		var (
			mu    sync.Mutex
			taken time.Time
			all   sync.WaitGroup
		)
		for range 12 {
			all.Go(func() {
				ctx, cancel := context.WithTimeout(t.Context(), bound)
				defer cancel()
				// ONE THAT RAN OUT OF TIME FAILS, as a job's does; what counts is who gets it.
				err := c.withCacheLock(cloningFor(ctx, "a clone"), time.Now(), func(time.Time) error {
					mu.Lock()
					defer mu.Unlock()
					if taken.IsZero() {
						taken = time.Now()
					}

					return nil
				})
				if err != nil && ctx.Err() == nil {
					t.Errorf("a clone with time left: %v", err)
				}
			})
			time.Sleep(every)
		}
		all.Wait()

		if limit := stale.Add(HeartbeatObservation + every); taken.IsZero() || taken.After(limit) {
			t.Errorf("the dead holder's lock was taken at %s, want by %s", taken, limit)
		}
	})
}

// WHERE NOTHING OF THIS PROCESS HAS THE LOCK, a job's operations stop taking turns at
// asking, so a store that does not answer fails them together, as it did without a line.
func TestJobsAskTogetherWhereTheLineDoesNotMove(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newCacheFake()
		inner := slowStore(f, 0, 0)
		c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
			if slices.Contains(args, "lock") {
				time.Sleep(30 * time.Second)

				return nil, errors.New("rbd: couldn't connect to the cluster")
			}

			return inner(ctx, bin, args)
		})

		began := time.Now()
		var all sync.WaitGroup
		for i := range 8 {
			all.Go(func() {
				err := c.withCacheLock(cloningFor(t.Context(), "a clone"), time.Now(),
					func(time.Time) error { return nil })
				if err == nil || !strings.Contains(err.Error(), "couldn't connect") {
					t.Errorf("clone %d = %v, want the store's own error", i, err)
				}
			})
		}
		all.Wait()
		if took := time.Since(began); took > 70*time.Second {
			t.Errorf("the last clone failed after %s, so they failed one after another", took)
		}
	})
}

// AN OPERATION THAT PANICS LEAVES THE LINE, or everything after it would wait for ever.
func TestAPanicLeavesTheLockLine(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := evictingClient(t, f, f.run)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic was swallowed")
			}
		}()
		err := c.withCacheLock(t.Context(), time.Now(), func(time.Time) error { panic("in hand") })
		t.Errorf("withCacheLock returned %v past a panic", err)
	}()
	if c.lockLine.holding != nil || len(c.lockLine.turns) != 0 {
		t.Error("the line still holds the operation that panicked")
	}
	if f.lockCookie != "" {
		t.Error("the lock is still held by the operation that panicked")
	}
	if err := c.withCacheLock(t.Context(), time.Now(), func(time.Time) error { return nil }); err != nil {
		t.Errorf("the next operation = %v, want the lock", err)
	}
}

// A JOB THAT TOOK THE LOCK FROM A SWEEP STILL COUNTS AS WAITING FOR IT, though it has left the
// line by the time the sweep asks; upkeep that has it does not.
func TestAJobThatHasTheLockStopsASweep(t *testing.T) {
	t.Parallel()

	for class, want := range map[lockClass]bool{lockForClone: true, lockForJob: true, lockForUpkeep: false} {
		var c Client
		turn := c.lockLine.enter("one", class)
		c.lockLine.took(turn)
		if got := c.evictionSpent(supersededSweepBudget, supersededSweepBudget, supersededSweepOnward); got != want {
			t.Errorf("a sweep past its budget beside a holder of class %d is spent %t, want %t", class, got, want)
		}
	}
}

// AN OPERATION WHOSE TIME RUNS OUT IN ITS ONLY ATTEMPT SAYS SO, whatever rbd answered: the store's
// breaker counts a caller's cancellation as no failure of the store.
func TestAnAttemptCutShortNamesTheCallersEnd(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	ctx, cancel := context.WithCancel(t.Context())
	c := evictingClient(t, f, func(asked context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "lock") {
			cancel()

			return nil, cacheExitError{code: 1, message: "exit status 1"}
		}

		return f.run(asked, bin, args)
	})
	err := c.withCacheLock(ctx, time.Now(), func(time.Time) error { return nil })
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "exit status 1") {
		t.Errorf("withCacheLock = %v, want the cancellation and rbd's answer", err)
	}
}

// slowStore is a cacheFake whose removals and lock commands take time, safe to share.
func slowStore(f *cacheFake, removal, command time.Duration) runner {
	var mu sync.Mutex

	return func(ctx context.Context, bin string, args []string) ([]byte, error) {
		switch {
		case slices.Contains(args, "lock"):
			time.Sleep(command)
		case slices.Contains(args, "rm") && !slices.Contains(args, "trash"):
			time.Sleep(removal)
		}
		mu.Lock()
		defer mu.Unlock()

		return f.run(ctx, bin, args)
	}
}

// SIXTEEN CLONES AT ONCE BESIDE AN EVICTION PASS wait for each other and for one hold of
// the pass, not for the pass to win the lock again and again; and the pass, letting every
// one of them go first, still removes a day's generations.
func TestClonesGoBeforeAnEvictionPassThatStillKeepsUp(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const generations, burst, bursts = 300, 16, 20

		old := time.Now().Add(-8 * 24 * time.Hour)
		f := newCacheFake()
		c := evictingClient(t, f, slowStore(f, time.Second, 50*time.Millisecond))
		for i := range generations {
			f.addVolume(expiredGeneration(old.Add(time.Duration(i)*time.Second), 'a'))
		}

		began := time.Now()
		evicted := make(chan error, 1)
		go func() { evicted <- c.Evict(t.Context(), 7*24*time.Hour) }()
		time.Sleep(2 * time.Second)

		var (
			mu      sync.Mutex
			longest time.Duration
		)
		for range bursts {
			var all sync.WaitGroup
			for range burst {
				all.Go(func() {
					asked := time.Now()
					var waited time.Duration
					if err := c.withCacheLock(cloningFor(t.Context(), "a clone"), time.Now(), func(time.Time) error {
						waited = time.Since(asked)
						time.Sleep(300 * time.Millisecond)

						return nil
					}); err != nil {
						t.Errorf("clone: %v", err)
					}
					mu.Lock()
					longest = max(longest, waited)
					mu.Unlock()
				})
			}
			all.Wait()
			time.Sleep(5 * time.Second)
		}

		// ONE HOLD OF THE PASS AND THE FIFTEEN CLONES AHEAD.
		if longest > 12*time.Second {
			t.Errorf("a clone waited %s, want at most one hold of the pass and the clones ahead", longest)
		}
		if err := <-evicted; err != nil && !strings.Contains(err.Error(), "wait for the next eviction pass") {
			t.Fatalf("Evict: %v", err)
		}
		left := 0
		for name := range f.images {
			if strings.Contains(name, "cache-g-") {
				left++
			}
		}
		if removed := generations - left; removed < 200 {
			t.Errorf("the pass removed %d generations in %s, so it did not keep up", removed, time.Since(began))
		}
	})
}

// WITHOUT A PAUSE BETWEEN CLONES THE PASS STILL TAKES ITS TURN once it has waited
// lockPatience, or a busy day would fill the pool.
func TestEvictionIsNotStarvedByClonesWithoutEnd(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		old := time.Now().Add(-8 * 24 * time.Hour)
		f := newCacheFake()
		c := evictingClient(t, f, slowStore(f, time.Second, 50*time.Millisecond))
		for i := range 50 {
			f.addVolume(expiredGeneration(old.Add(time.Duration(i)*time.Second), 'a'))
		}

		ctx, stop := context.WithCancel(t.Context())
		var all sync.WaitGroup
		for range 4 {
			all.Go(func() {
				for ctx.Err() == nil {
					err := c.withCacheLock(cloningFor(ctx, "a clone"), time.Now(), func(time.Time) error {
						time.Sleep(time.Second)

						return nil
					})
					if err != nil && ctx.Err() == nil {
						t.Errorf("clone: %v", err)
					}
				}
			})
		}

		began := time.Now()
		err := c.Evict(t.Context(), 7*24*time.Hour)
		took := time.Since(began)
		stop()
		all.Wait()
		if err != nil {
			t.Fatalf("Evict: %v", err)
		}
		// A GENERATION EVERY lockPatience AND A HOLD, at the least.
		if limit := 50 * (lockPatience + 5*time.Second); took > limit {
			t.Errorf("50 generations took %s beside clones without end, want at most %s", took, limit)
		}
	})
}

// WHAT THE LOCK WAS HELD FOR IS LOGGED BY OPERATION, and a wait says what this process is
// doing with it, since a holder is named by its process alone.
func TestTheLocksUsesAreLogged(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newCacheFake()
		c := evictingClient(t, f, slowStore(f, 0, 0))
		var out bytes.Buffer
		var mu sync.Mutex
		c.log = slog.New(slog.NewTextHandler(&lockedWriter{mu: &mu, w: &out, wrote: func(line string) {
			if strings.Contains(line, "held the cache index lock") && strings.HasPrefix(c.lockLine.doing(), "a long one") {
				t.Error("an operation logs its hold while it still keeps the line")
			}
		}}, nil))

		hold := func(op string, for_ time.Duration) {
			if err := c.withCacheLock(cloningFor(t.Context(), op), time.Now(), func(time.Time) error {
				time.Sleep(for_)

				return nil
			}); err != nil {
				t.Errorf("%s: %v", op, err)
			}
		}
		var all sync.WaitGroup
		all.Go(func() { hold("a long one", 20*time.Second) })
		time.Sleep(time.Second)
		all.Go(func() { hold("a short one", 2*time.Second) })
		all.Wait()
		time.Sleep(lockUseEvery)
		hold("a last one", time.Second)

		mu.Lock()
		defer mu.Unlock()
		for _, want := range []string{
			`op="a short one" waited=15s`, `this_process="a long one, for 16s"`,
			`a long one: 1 held 20s, longest 20s, longest wait 0s`,
			`a short one: 1 held 2s, longest 2s, longest wait 19s`, `a last one: 1 held 1s`,
		} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("the log lacks %q:\n%s", want, out.String())
			}
		}
	})
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
	// wrote sees every line.
	wrote func(line string)
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.wrote(string(p))

	return w.w.Write(p)
}

// EVERY OPERATION IS IN THE CLASS IT SHOULD BE, as the line sees it when the operation
// itself asks for the lock: a job's clone first, all background work last.
func TestOperationsWaitInTheirOwnClass(t *testing.T) {
	t.Parallel()

	const key = "acme/api/sticky-ref/a/npm"

	f := newCacheFake()
	c := cacheClient(t, f)
	idle := time.Now().UTC().Add(-2 * time.Hour)
	quotaGeneration(t, f, c, key, idle, 1)
	f.addVolume(expiredGeneration(time.Now().Add(-8*24*time.Hour), 'a'))

	seen := map[string]lockClass{}
	inner := c.run
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "lock") && slices.Contains(args, "add") {
			for _, turn := range c.lockLine.turns {
				seen[turn.op] = turn.class
			}
		}

		return inner(ctx, bin, args)
	}
	volume, err := c.Clone(t.Context(), key, "g1")
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}
	if err := c.Discard(t.Context(), volume); err != nil {
		t.Fatalf("Discard: %v", err)
	}
	if _, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, []QuotaMark{{Key: key, LastUsed: idle}}); err != nil {
		t.Fatalf("SetQuotaMarks: %v", err)
	}
	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict: %v", err)
	}
	f.metadata[c.cacheIndex()][fenceKey("gone")] = "1"
	if n, err := c.collectFences(t.Context(), time.Minute, time.Millisecond); err != nil || n != 1 {
		t.Fatalf("collectFences = %d, %v", n, err)
	}
	for op, want := range map[string]lockClass{
		"a clone": lockForClone, "a discard": lockForJob, "collecting fence records": lockForUpkeep,
		"setting quota marks": lockForUpkeep, evictExpired.String(): lockForUpkeep,
	} {
		if got, ok := seen[op]; !ok || got != want {
			t.Errorf("%s asked in class %d (%v), want %d; saw %v", op, got, ok, want, seen)
		}
	}

	// A CLONE'S OWN CLEANUP keeps the clone's place, since a job waits on it too.
	primary := errors.New("the clone failed")
	if err := c.cleanupCloneFailure(t.Context(), "lease", volume.Handle, primary); !errors.Is(err, primary) {
		t.Fatalf("cleanupCloneFailure = %v", err)
	}
	if got := seen["a discard"]; got != lockForClone {
		t.Errorf("a clone's cleanup asked in class %d, want %d", got, lockForClone)
	}
}

// A PASS LETS GO OF THE LOCK SOON AFTER A JOB ASKS, not at the end of its hold.
func TestAPassLetsGoEarlyForAWaitingClone(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		old := time.Now().Add(-8 * 24 * time.Hour)
		f := newCacheFake()
		c := evictingClient(t, f, slowStore(f, 200*time.Millisecond, 0))
		for i := range 100 {
			f.addVolume(expiredGeneration(old.Add(time.Duration(i)*time.Second), 'a'))
		}
		evicted := make(chan error, 1)
		go func() { evicted <- c.Evict(t.Context(), 7*24*time.Hour) }()
		// JUST INSIDE ITS FIRST HOLD.
		time.Sleep(100 * time.Millisecond)

		asked := time.Now()
		if err := c.withCacheLock(cloningFor(t.Context(), "a clone"), time.Now(),
			func(time.Time) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(asked); waited > upkeepYieldAfter+time.Second {
			t.Errorf("the clone waited %s, want the pass to let go %s into its hold", waited, upkeepYieldAfter)
		}
		if err := <-evicted; err != nil {
			t.Fatalf("Evict: %v", err)
		}
	})
}

// UPKEEP THAT FOUND THE LOCK HELD BY ANOTHER HOST DOES NOT KEEP A CLONE BEHIND IT.
func TestACloneGoesBeforeUpkeepWaitingForAnotherHost(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newCacheFake()
		run := slowStore(f, 0, 0)
		c, elsewhere := evictingClient(t, f, run), evictingClient(t, f, run)

		var (
			mu   sync.Mutex
			went []string
			all  sync.WaitGroup
		)
		hold := func(client *Client, ctx context.Context, op string, length time.Duration) {
			all.Go(func() {
				if err := client.withCacheLock(ctx, time.Now(), func(time.Time) error {
					mu.Lock()
					went = append(went, op)
					mu.Unlock()
					time.Sleep(length)

					return nil
				}); err != nil {
					t.Errorf("%s: %v", op, err)
				}
			})
			time.Sleep(time.Second)
		}
		hold(elsewhere, cloningFor(t.Context(), "elsewhere"), "elsewhere", 5*time.Second)
		hold(c, upkeepFor(t.Context(), "upkeep"), "upkeep", 0)
		hold(c, cloningFor(t.Context(), "clone"), "clone", 0)
		all.Wait()

		if want := []string{"elsewhere", "clone", "upkeep"}; !slices.Equal(went, want) {
			t.Errorf("went %v, want %v", went, want)
		}
	})
}

// EVERY KIND OF UPKEEP LETS GO EARLY for a job, not eviction alone.
func TestIndexUpkeepLetsGoEarlyForAWaitingClone(t *testing.T) {
	t.Parallel()

	const a, b = "acme/api/sticky-ref/a/npm", "acme/api/sticky-ref/b/npm"

	f := newCacheFake()
	idle := time.Now().UTC().Add(-2 * time.Hour)
	c, _ := quotaClock(t, f, 2*upkeepYieldAfter, 0)
	quotaGeneration(t, f, c, a, idle, 1)
	quotaGeneration(t, f, c, b, idle, 2)
	index := f.metadata[c.cacheIndex()]
	index[fenceKey("gone-1")], index[fenceKey("gone-2")], index[fenceCounterKey] = "1", "2", "9"
	clock := c.clock()
	c.clock = func() time.Time { return clock }
	f.onMetaRemove = func(string) error {
		clock = clock.Add(2 * upkeepYieldAfter)

		return nil
	}
	inner := c.run
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "image-meta") && slices.Contains(args, "set") {
			clock = clock.Add(2 * upkeepYieldAfter)
		}

		return inner(ctx, bin, args)
	}

	c.lockLine.took(c.lockLine.enter("upkeep", lockForUpkeep))
	c.lockLine.enter("clone", lockForClone)

	if removed, more, err := c.collectFenceBatch(t.Context()); err != nil || removed != 1 || !more {
		t.Errorf("collectFenceBatch = %d, %v, %v, want one removal and more left", removed, more, err)
	}
	pass := quotaMarkPass{wanted: map[string]time.Time{a: idle, b: idle}, inScope: func(string) bool { return true }}
	if err := c.applyQuotaMarks(t.Context(), clock, &pass); !errors.Is(err, errQuotaHoldSpent) {
		t.Errorf("applyQuotaMarks = %v, want its hold spent after one write", err)
	}
	if pass.writing != a || quotaMarked(t, f, c, generationKey(b, "g2")) {
		t.Error("the quota's hold went on past its first writes")
	}
}

// A SWEEP GOES ON PAST ITS BUDGET WHILE NO JOB WAITS, to its own bound, and ends at the
// budget where one does.
func TestASweepGoesOnWhileNoJobWaits(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		busy bool
		want time.Duration
	}{"idle": {want: supersededSweepOnward}, "busy": {busy: true, want: supersededSweepBudget}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				const removal = 2 * time.Second

				now := time.Now().UTC()
				f := newCacheFake()
				c := evictingClient(t, f, slowStore(f, removal, 0))
				var (
					out bytes.Buffer
					mu  sync.Mutex
				)
				c.log = slog.New(slog.NewTextHandler(&lockedWriter{mu: &mu, w: &out, wrote: func(string) {}}, nil))
				record := func(generation string, used time.Time) cachePointer {
					return cachePointer{Key: "acme/api/go", Generation: generation, Handle: generation,
						UsedAt: used, RetentionHours: 7 * 24}
				}
				current := expiredGeneration(now, 'a')
				f.addVolume(current)
				setIndexRecord(t, f, c, pointerKey("acme/api/go"), record(current, now))
				// ONE STILL INSIDE ITS HOUR is not one the sweep could take.
				grace := expiredGeneration(now.Add(-time.Minute), 'c')
				f.addVolume(grace)
				f.metadata[grace] = map[string]string{cacheMetaPrefix + "used_at": now.Format(time.RFC3339Nano)}
				setIndexRecord(t, f, c, generationKey("acme/api/go", grace), record(grace, now))
				const superseded = 200
				for i := range superseded {
					used := now.Add(-3*time.Hour + time.Duration(i)*time.Second)
					handle := expiredGeneration(used, 'b')
					f.addVolume(handle)
					f.metadata[handle] = map[string]string{cacheMetaPrefix + "used_at": used.Format(time.RFC3339Nano)}
					setIndexRecord(t, f, c, generationKey("acme/api/go", handle), record(handle, used))
				}

				ctx, stop := context.WithCancel(t.Context())
				var all sync.WaitGroup
				if tc.busy {
					for range 3 {
						all.Go(func() {
							for ctx.Err() == nil {
								err := c.withCacheLock(cloningFor(ctx, "a clone"), time.Now(), func(time.Time) error {
									time.Sleep(time.Second)

									return nil
								})
								if err != nil && ctx.Err() == nil {
									t.Errorf("clone: %v", err)
								}
							}
						})
					}
				}
				err := c.EvictSuperseded(t.Context())
				stop()
				all.Wait()
				if err == nil || !strings.Contains(err.Error(), "short hold(s), so") {
					t.Fatalf("EvictSuperseded = %v, want what is left said", err)
				}

				left := 0
				for name := range f.images {
					if strings.Contains(name, "cache-g-") {
						left++
					}
				}
				removed := superseded + 2 - left
				mu.Lock()
				defer mu.Unlock()
				if want := fmt.Sprintf("past_grace=%d removed=%d ", superseded, removed); strings.Count(out.String(), want) != 1 {
					t.Errorf("the sweep's line lacks %q:\n%s", want, out.String())
				}
				held := time.Duration(removed) * removal
				if held < tc.want-evictionHoldLimit || held > tc.want+evictionHoldLimit {
					t.Errorf("the sweep's removals took %s, want about %s", held, tc.want)
				}
			})
		})
	}
}
