package ceph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	storecontract "github.com/billet-dev/billet/internal/store"
)

// lockHolds times every hold of the cache lock run makes on clock, from the `lock add`
// that took it to the `lock rm` that let it go.
func lockHolds(run runner, clock func() time.Time) (runner, func() []time.Duration) {
	var (
		taken time.Time
		holds []time.Duration
	)

	return func(ctx context.Context, bin string, args []string) ([]byte, error) {
		out, err := run(ctx, bin, args)
		if err == nil && slices.Contains(args, "lock") {
			switch {
			case slices.Contains(args, "add"):
				taken = clock()
			case slices.Contains(args, "rm"):
				holds = append(holds, clock().Sub(taken))
			}
		}

		return out, err
	}, func() []time.Duration { return holds }
}

// A PASS NEVER HOLDS THE LOCK PAST evictionHoldLimit AND THE REMOVAL IN HAND, and still
// removes everything its budget reaches: a job waiting to clone gives up after a minute.
func TestAnEvictionPassLetsTheLockGoEveryFewSeconds(t *testing.T) {
	t.Parallel()

	const removal = 2 * time.Second

	old := time.Now().Add(-8 * 24 * time.Hour)
	f := newCacheFake()
	clock := time.Now()
	run, holds := lockHolds(func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "rm") && !slices.Contains(args, "lock") && !slices.Contains(args, "trash") {
			clock = clock.Add(removal)
		}

		return f.run(ctx, bin, args)
	}, func() time.Time { return clock })
	c := evictingClient(t, f, run)
	c.clock = func() time.Time { return clock }
	c.cacheLockRetry = time.Millisecond

	var generations []string
	for i := range 20 {
		generations = append(generations, expiredGeneration(old.Add(time.Duration(i)*time.Second), 'a'))
		f.addVolume(generations[i])
	}

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict: %v", err)
	}

	for _, generation := range generations {
		if f.images[generation] {
			t.Errorf("the pass kept %s, inside its budget", generation)
		}
	}
	if len(holds()) < 4 {
		t.Fatalf("the pass took the lock %d times for 40 s of removals", len(holds()))
	}
	for i, held := range holds() {
		if held > evictionHoldLimit+removal {
			t.Errorf("hold %d lasted %s, want at most %s and one removal", i+1, held, evictionHoldLimit)
		}
	}
}

// AN OPERATION WAITING FOR THE LOCK GETS IT WELL INSIDE A JOB'S MINUTE while a pass spends
// its whole budget, which one hold of that budget never let it (the reference deployment,
// December 2026: a breaker opened beside a pass that held the lock for five minutes).
func TestAnOperationTakesTheLockWhileAPassSpendsItsBudget(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		old := time.Now().Add(-8 * 24 * time.Hour)
		f := newCacheFake()

		var mu sync.Mutex
		c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
			if slices.Contains(args, "rm") && !slices.Contains(args, "lock") && !slices.Contains(args, "trash") {
				time.Sleep(2 * time.Second)
			}
			mu.Lock()
			defer mu.Unlock()

			return f.run(ctx, bin, args)
		})
		for i := range 200 {
			f.addVolume(expiredGeneration(old.Add(time.Duration(i)*time.Second), 'a'))
		}

		evicted := make(chan error, 1)
		began := time.Now()
		go func() { evicted <- c.Evict(t.Context(), 7*24*time.Hour) }()
		time.Sleep(time.Second)

		for i := range 10 {
			asked := time.Now()
			if err := c.withCacheLock(t.Context(), time.Now(), func(time.Time) error { return nil }); err != nil {
				t.Fatalf("operation %d: %v", i+1, err)
			}
			if waited := time.Since(asked); waited > 30*time.Second {
				t.Errorf("operation %d waited %s for the lock, want well inside a job's minute", i+1, waited)
			}
			time.Sleep(10 * time.Second)
		}

		if err := <-evicted; err == nil || !strings.Contains(err.Error(), "wait for the next eviction pass") {
			t.Errorf("Evict = %v, want it to spend its budget and say so", err)
		}
		if took := time.Since(began); took < evictionLockBudget {
			t.Errorf("the pass ended after %s, so it did not spend its budget beside the operations", took)
		}
	})
}

// EVERY HOLD DOES ONE THING, however slow reading the index is: an eviction that only ever
// yielded would remove nothing for as long as the store was slow.
func TestAnEvictionWhoseIndexIsSlowToReadStillRemoves(t *testing.T) {
	t.Parallel()

	old := time.Now().Add(-8 * 24 * time.Hour)
	f := newCacheFake()
	clock := time.Now()
	c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "image-meta") && slices.Contains(args, "list") {
			clock = clock.Add(2 * evictionHoldLimit)
		}

		return f.run(ctx, bin, args)
	})
	c.clock = func() time.Time { return clock }
	c.cacheLockRetry = time.Millisecond
	f.metadata[c.cacheIndex()] = map[string]string{}
	generations := []string{expiredGeneration(old, '1'), expiredGeneration(old, '2'), expiredGeneration(old, '3')}
	for _, generation := range generations {
		f.addVolume(generation)
	}

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict: %v", err)
	}
	for _, generation := range generations {
		if f.images[generation] {
			t.Errorf("the pass kept %s", generation)
		}
	}
}

// A GENERATION THAT FAILED IS NOT TRIED AGAIN BY ITS ROUND'S LATER HOLDS, which read the
// whole list again: pressure begins from the least recently used at every hold.
func TestAHoldGoesOnPastWhatItsRoundTried(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	f := newCacheFake()
	clock := now
	var handles []string
	attempts := map[string]int{}
	c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "rm") && !slices.Contains(args, "lock") && !slices.Contains(args, "trash") {
			clock = clock.Add(evictionHoldLimit)
			for _, handle := range handles {
				if slices.Contains(args, handle) {
					attempts[handle]++
				}
			}
			if slices.Contains(args, handles[0]) {
				return nil, errors.New("injected remove failure")
			}
		}

		return f.run(ctx, bin, args)
	})
	c.clock = func() time.Time { return clock }
	c.cacheLockRetry = time.Millisecond

	for i := range 4 {
		used := now.Add(-time.Duration(20-i) * time.Hour)
		handle := expiredGeneration(used, byte('1'+i))
		handles = append(handles, handle)
		f.addVolume(handle)
		f.metadata[handle] = map[string]string{cacheMetaPrefix + "used_at": used.Format(time.RFC3339Nano)}
		key := fmt.Sprintf("acme/api/%d", i)
		record := cachePointer{Key: key, Generation: "gen", Handle: handle, UsedAt: used, RetentionHours: 7 * 24}
		setIndexRecord(t, f, c, pointerKey(key), record)
		setIndexRecord(t, f, c, generationKey(key, "gen"), record)
	}

	lap := evictionLap{budget: time.Hour, tried: map[string]bool{}}
	for holds := 0; ; holds++ {
		if holds > 8 {
			t.Fatalf("the round never ended: attempts %v", attempts)
		}
		r := c.evictGenerations(t.Context(), pressureIdle, clock, &lap, evictPressure, 0)
		if r.stop != nil {
			t.Fatalf("hold %d stopped: %v", holds+1, r.stop)
		}
		if !r.yielded {
			break
		}
	}

	for i, handle := range handles {
		if attempts[handle] != 1 {
			t.Errorf("the round tried generation %d %d times, want once", i, attempts[handle])
		}
		if f.images[handle] != (i == 0) {
			t.Errorf("generation %d kept %v", i, f.images[handle])
		}
	}
}

// MARKING LETS THE LOCK GO BETWEEN KEYS TOO, and settles every key once.
func TestSettingQuotaMarksLetsTheLockGoEveryFewSeconds(t *testing.T) {
	t.Parallel()

	const write = time.Second

	f := newCacheFake()
	c := cacheClient(t, f)
	idle := time.Now().UTC().Add(-2 * time.Hour)
	var take []QuotaMark
	var want []string
	for i := range 9 {
		key := fmt.Sprintf("acme/api/sticky-ref/%d/npm", i)
		quotaGeneration(t, f, c, key, idle, i+1)
		take, want = append(take, QuotaMark{Key: key, LastUsed: idle}), append(want, key)
	}

	clock := time.Now()
	run, holds := lockHolds(func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "image-meta") && slices.Contains(args, "set") {
			clock = clock.Add(write)
		}

		return f.run(ctx, bin, args)
	}, func() time.Time { return clock })
	c.run = run
	c.clock = func() time.Time { return clock }
	c.cacheLockRetry = time.Millisecond

	marked, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, take)
	if err != nil || !slices.Equal(marked, want) {
		t.Fatalf("SetQuotaMarks = %v, %v, want every key once", marked, err)
	}
	for _, key := range want {
		var record cachePointer
		if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][pointerKey(key)]), &record); err != nil || !record.Expired {
			t.Errorf("%s is marked %v (%v)", key, record.Expired, err)
		}
	}
	if len(holds()) < 2 {
		t.Fatalf("marking took the lock %d time(s)", len(holds()))
	}
	for i, held := range holds() {
		if held > evictionHoldLimit+3*write {
			t.Errorf("hold %d lasted %s, want at most %s and one key", i+1, held, evictionHoldLimit)
		}
	}
}

// A WAIT THAT GIVES UP NAMES WHAT WAITED, FOR HOW LONG AND WHO HELD THE LOCK, and the log
// has said so while it still waited: by the time anyone looks, the holder is gone.
func TestALockWaitNamesItsHolder(t *testing.T) {
	t.Parallel()

	// THE DEADLINE LANDS BETWEEN TWO ATTEMPTS, AND INSIDE ONE.
	for name, answer := range map[string]time.Duration{"between attempts": 0, "during an attempt": 7 * time.Second} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				holder := fmt.Sprintf("billet-import-otherhost-7-deadbeefdeadbeef-%d", time.Now().Unix())
				f := newCacheFake()
				f.lockCookie = holder

				var logged bytes.Buffer
				c := cacheClient(t, f, WithLockLog(slog.New(slog.NewTextHandler(&logged, nil))))
				c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
					if slices.Contains(args, "lock") && slices.Contains(args, "add") && !sleepFor(ctx, answer) {
						return nil, ctx.Err()
					}

					return f.run(ctx, bin, args)
				}

				// OFF THE RETRIES' OWN BEAT, so the deadline never ties with one.
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute+10*time.Millisecond)
				defer cancel()

				_, err := c.Clone(ctx, "acme/api/go", "gen")
				if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, storecontract.ErrMiss) {
					t.Fatalf("Clone = %v, want its deadline", err)
				}
				for _, said := range []string{"a clone waited 1m0s", holder} {
					if !strings.Contains(err.Error(), said) {
						t.Errorf("Clone = %v, want it to say %q", err, said)
					}
				}
				if n := strings.Count(logged.String(), "still waiting for the cache index lock"); n != 1 ||
					!strings.Contains(logged.String(), holder) || !strings.Contains(logged.String(), `op="a clone"`) {
					t.Errorf("the wait was logged %d time(s): %s", n, logged.String())
				}
			})
		})
	}
}

// A LONG HOLD IS LOGGED BY WHAT HELD IT, and an ordinary one is not.
func TestALongHoldOfTheLockIsLogged(t *testing.T) {
	t.Parallel()

	for held, want := range map[time.Duration]int{cacheLockSlow - time.Second: 0, cacheLockSlow: 1} {
		f := newCacheFake()
		var logged bytes.Buffer
		c := cacheClient(t, f, WithLockLog(slog.New(slog.NewTextHandler(&logged, nil))))
		clock := time.Now()
		c.clock = func() time.Time { return clock }

		if err := c.withCacheLock(lockingFor(t.Context(), "a slow thing"), time.Now(), func(time.Time) error {
			clock = clock.Add(held)

			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(logged.String(), `op="a slow thing" held=15s`); n != want {
			t.Errorf("a hold of %s was logged %d time(s), want %d: %s", held, n, want, logged.String())
		}
	}
}
