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

// longHold is far past any hold of background work.
const longHold = 5 * time.Second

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

// A PASS THAT TOOK THE LOCK AT ONCE NEVER HOLDS IT PAST upkeepYieldAfter AND THE REMOVAL IN HAND, and still
// removes everything its budget reaches: a job waiting to clone gives up after a minute.
func TestAnEvictionPassLetsTheLockGoEveryFewSeconds(t *testing.T) {
	t.Parallel()

	const removal = 2 * time.Second

	old := time.Now().Add(-8 * 24 * time.Hour)
	f := newCacheFake()
	clock := time.Now()
	run, holds := lockHolds(func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if removesGeneration(args) {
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
		if held > upkeepYieldAfter+removal {
			t.Errorf("hold %d lasted %s, want at most %s and one removal", i+1, held, upkeepYieldAfter)
		}
	}
}

// AN OPERATOR'S EVICTION LETS THE LOCK GO AFTER A SECOND AND THE REMOVAL IN HAND: it runs in a
// process of its own, so it never sees that a job of the node's waits.
func TestAnEvictionToAGoalHoldsTheLockForASecondAtATime(t *testing.T) {
	t.Parallel()

	const removal = 600 * time.Millisecond

	f, c, handles := evictToFake(t, 10)
	clock := time.Now()
	run, holds := lockHolds(func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if removesGeneration(args) {
			clock = clock.Add(removal)
		}

		return f.run(ctx, bin, args)
	}, func() time.Time { return clock })
	c.run, c.clock, c.cacheLockRetry = run, func() time.Time { return clock }, time.Millisecond

	report, err := c.EvictTo(t.Context(), EvictGoal{Fill: 0.01})
	if err != nil || !report.Met || report.Evicted != len(handles) {
		t.Fatalf("EvictTo = %+v, %v, want all %d taken", report, err, len(handles))
	}

	// TWO REMOVALS A HOLD: the second is in hand as the second passes.
	if len(holds()) < len(handles)/2 {
		t.Fatalf("it took the lock %d times for %d removals of %s", len(holds()), len(handles), removal)
	}
	for i, held := range holds() {
		if held > upkeepYieldAfter+removal {
			t.Errorf("hold %d lasted %s, want at most %s and one removal", i+1, held, upkeepYieldAfter)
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
			if removesGeneration(args) {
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
			clock = clock.Add(2 * longHold)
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
		if removesGeneration(args) {
			clock = clock.Add(longHold)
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
	holds := 0
	for ; ; holds++ {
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

	if holds != 3 {
		t.Fatalf("the round let the lock go %d times over four removals of a whole hold each, want after each but "+
			"the last", holds)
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
		if held > upkeepYieldAfter+3*write {
			t.Errorf("hold %d lasted %s, want at most %s and one key", i+1, held, upkeepYieldAfter)
		}
	}
}

// A WAIT THAT GIVES UP NAMES WHAT WAITED, FOR HOW LONG AND WHO HELD THE LOCK, and the log
// has said so while it still waited: by the time anyone looks, the holder is gone.
func TestALockWaitNamesItsHolder(t *testing.T) {
	t.Parallel()

	// THE DEADLINE LANDS BETWEEN TWO ATTEMPTS, AND INSIDE ONE, which is let finish (rbdWrite).
	for name, tc := range map[string]struct {
		answer time.Duration
		waited string
	}{
		"between attempts":  {waited: "a clone waited 1m0s"},
		"during an attempt": {answer: 7 * time.Second, waited: "a clone waited 1m5s"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				holder := fmt.Sprintf("billet-import-otherhost-7-deadbeefdeadbeef-%d", time.Now().Unix())
				f := newCacheFake()
				f.lockCookie = holder

				var logged bytes.Buffer
				c := cacheClient(t, f, WithLockLog(slog.New(slog.NewTextHandler(&logged, nil))))
				c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
					if slices.Contains(args, "lock") && slices.Contains(args, "add") && !sleepFor(ctx, tc.answer) {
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
				for _, said := range []string{tc.waited, holder} {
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
		if want == 0 && logged.Len() > 0 {
			t.Errorf("a hold of %s was logged: %s", held, logged.String())
		}
		if n := strings.Count(logged.String(), `op="a slow thing" held=15s`); n != want {
			t.Errorf("a hold of %s was logged %d time(s), want %d: %s", held, n, want, logged.String())
		}
	}
}

// quotaClock is a client whose clock moves by write at every index write and by release at
// every release of the lock, with what each hold of the lock took.
func quotaClock(t *testing.T, f *cacheFake, write, release time.Duration) (*Client, func() []time.Duration) {
	t.Helper()

	c := cacheClient(t, f)
	clock := time.Now()
	run, holds := lockHolds(func(ctx context.Context, bin string, args []string) ([]byte, error) {
		switch {
		case slices.Contains(args, "image-meta") && slices.Contains(args, "set"):
			clock = clock.Add(write)
		case slices.Contains(args, "lock") && slices.Contains(args, "rm"):
			clock = clock.Add(release)
		}

		return f.run(ctx, bin, args)
	}, func() time.Time { return clock })
	c.run = run
	c.clock = func() time.Time { return clock }
	c.cacheLockRetry = time.Millisecond

	return c, holds
}

func quotaMarked(t *testing.T, f *cacheFake, c *Client, name string) bool {
	t.Helper()

	var record cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][name]), &record); err != nil {
		t.Fatalf("%s: %v", name, err)
	}

	return record.Expired
}

// ONE KEY'S LINEAGE IS MARKED ACROSS HOLDS TOO: a hundred generations of a second each
// would otherwise hold the lock past every waiting job's minute.
func TestMarkingOneLongLineageLetsTheLockGo(t *testing.T) {
	t.Parallel()

	const key, lineage = "acme/api/sticky-ref/7/npm", 30

	f := newCacheFake()
	idle := time.Now().UTC().Add(-2 * time.Hour)
	c, holds := quotaClock(t, f, time.Second, 0)
	for i := range lineage {
		quotaGeneration(t, f, c, key, idle, i+1)
	}
	before := len(holds())

	marked, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, []QuotaMark{{Key: key, LastUsed: idle}})
	if err != nil || !slices.Equal(marked, []string{key}) {
		t.Fatalf("SetQuotaMarks = %v, %v", marked, err)
	}
	if !quotaMarked(t, f, c, pointerKey(key)) {
		t.Error("the pointer was left unmarked")
	}
	for i := range lineage {
		if !quotaMarked(t, f, c, generationKey(key, fmt.Sprintf("g%d", i+1))) {
			t.Errorf("generation %d was left unmarked", i+1)
		}
	}
	for i, held := range holds()[before:] {
		if held > upkeepYieldAfter {
			t.Errorf("hold %d lasted %s, want at most %s", i+1, held, upkeepYieldAfter)
		}
	}
}

// TWO PASSES TAKING TURNS AT THE LOCK LEAVE ONE PLAN, never marks of both: going on from a
// key, the first would mark b after the second withdrew it and marked a.
func TestTwoQuotaPassesLeaveOnePlan(t *testing.T) {
	t.Parallel()

	const a, b = "acme/api/sticky-ref/a/npm", "acme/api/sticky-ref/b/npm"

	f := newCacheFake()
	idle := time.Now().UTC().Add(-2 * time.Hour)
	c, _ := quotaClock(t, f, longHold, 0)
	quotaGeneration(t, f, c, a, idle, 1)
	quotaGeneration(t, f, c, b, idle, 2)
	if _, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, []QuotaMark{{Key: a, LastUsed: idle}}); err != nil {
		t.Fatal(err)
	}

	// ANOTHER HOST'S PASS, so its own client: one process's passes wait in one line.
	other := cacheClient(t, f)
	other.run, other.clock, other.cacheLockRetry = c.run, c.clock, c.cacheLockRetry

	inner, releases, second := c.run, 0, false
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		out, err := inner(ctx, bin, args)
		if !second && slices.Contains(args, "lock") && slices.Contains(args, "rm") {
			// AFTER THE FIRST PASS WITHDREW a WHOLE, which takes its first two holds.
			releases++
			if releases == 2 {
				second = true
				if _, err := other.SetQuotaMarks(ctx, []string{"acme/api/"}, []QuotaMark{{Key: a, LastUsed: idle}}); err != nil {
					t.Errorf("the second pass: %v", err)
				}
			}
		}

		return out, err
	}
	marked, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, []QuotaMark{{Key: b, LastUsed: idle}})
	if err != nil || !slices.Equal(marked, []string{b}) || !second {
		t.Fatalf("SetQuotaMarks = %v, %v with the second pass run %v", marked, err, second)
	}
	if quotaMarked(t, f, c, pointerKey(a)) || quotaMarked(t, f, c, generationKey(a, "g1")) {
		t.Error("a is still marked, which the pass that finished last did not choose")
	}
}

// ITS BUDGET COUNTS EACH HOLD'S RELEASE, which every writer waits for as well, and the key
// in hand is finished past it, ahead of one that came free meanwhile: a write of 5 s and a
// release of 7 s spend the minute halfway through the third key.
func TestMarkingChargesTheLocksReleaseAndFinishesItsKey(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	idle := time.Now().UTC().Add(-2 * time.Hour)
	c, holds := quotaClock(t, f, longHold, longHold+2*time.Second)
	var take []QuotaMark
	var keys []string
	for i := range 6 {
		key := fmt.Sprintf("acme/api/sticky-ref/%02d/npm", i)
		quotaGeneration(t, f, c, key, idle, i+1)
		take, keys = append(take, QuotaMark{Key: key, LastUsed: idle}), append(keys, key)
	}

	// THE FIRST KEY IS A JOB'S until five writes are done.
	active, err := json.Marshal(cacheActive{Key: keys[0], Generation: "g1", Expires: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	f.metadata[c.cacheIndex()][cacheMetaPrefix+"active.job"] = string(active)
	inner, writes := c.run, 0
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "image-meta") && slices.Contains(args, "set") {
			writes++
			if writes == 5 {
				delete(f.metadata[c.cacheIndex()], cacheMetaPrefix+"active.job")
			}
		}

		return inner(ctx, bin, args)
	}
	before := len(holds())

	marked, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, take)
	if !errors.Is(err, ErrQuotaMarkBudget) {
		t.Fatalf("SetQuotaMarks = %v, want its budget spent", err)
	}
	if writes != 6 || len(holds())-before != 6 {
		t.Errorf("the pass wrote %d records in %d holds, want 6 in 6", writes, len(holds())-before)
	}
	for i, key := range keys {
		pointer, generation := quotaMarked(t, f, c, pointerKey(key)), quotaMarked(t, f, c, generationKey(key,
			fmt.Sprintf("g%d", i+1)))
		if want := i >= 1 && i <= 3; pointer != want || generation != want {
			t.Errorf("key %d: pointer marked %v, generation %v; want both %v", i, pointer, generation, want)
		}
	}
	if !slices.Equal(marked, keys[1:4]) {
		t.Errorf("marked %v, want every key that stands marked, %v", marked, keys[1:4])
	}
}

// TWO PASSES THAT WANT ONE KEY OPPOSITELY BOTH END: finishing a key past the budget is
// bounded too, or each would undo the other's last write for ever.
func TestAQuotaPassWhoseWritesAreUndoneEnds(t *testing.T) {
	t.Parallel()

	const key = "acme/api/sticky-ref/7/npm"

	f := newCacheFake()
	idle := time.Now().UTC().Add(-2 * time.Hour)
	c, holds := quotaClock(t, f, longHold, time.Second)
	quotaGeneration(t, f, c, key, idle, 1)
	unmarked := f.metadata[c.cacheIndex()][generationKey(key, "g1")]

	// THE HOLD WHOSE RELEASE SPENDS THE LAST OF IT, in which the context ends too.
	want := int(2 * quotaMarkBudget / (longHold + time.Second))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	inner := c.run
	c.run = func(runCtx context.Context, bin string, args []string) ([]byte, error) {
		out, err := inner(runCtx, bin, args)
		if slices.Contains(args, "lock") && slices.Contains(args, "rm") {
			f.metadata[c.cacheIndex()][generationKey(key, "g1")] = unmarked
			if len(holds()) == want || len(holds()) > 100 {
				cancel()
			}
		}

		return out, err
	}

	_, err := c.SetQuotaMarks(ctx, []string{"acme/api/"}, []QuotaMark{{Key: key, LastUsed: idle}})
	if !errors.Is(err, ErrQuotaMarkBudget) || !errors.Is(err, context.Canceled) {
		t.Fatalf("SetQuotaMarks = %v after %d holds, want its budget spent and its context's end", err, len(holds()))
	}
	if len(holds()) != want {
		t.Errorf("the pass took the lock %d times, want %d", len(holds()), want)
	}
}

// A BUDGET SPENT BETWEEN TWO REMOVALS ENDS THE PASS, in the release without the lock being
// taken again, or in the next hold's read of the index, and the next pass begins after what
// this one judged, whatever protected generations its list begins with.
func TestABudgetSpentBetweenRemovalsEndsThePass(t *testing.T) {
	t.Parallel()

	for where, holds := range map[string]int{"the release": 1, "the next read": 2, "the index's cleanup": 2} {
		t.Run(where, func(t *testing.T) {
			t.Parallel()
			budgetSpentIn(t, where, holds)
		})
	}
}

func budgetSpentIn(t *testing.T, where string, holds int) {
	t.Helper()

	old := time.Now().Add(-8 * 24 * time.Hour)
	f := newCacheFake()
	clock := time.Now()
	taken := 0
	index := cacheClient(t, f).cacheIndex()
	record := func(handle string, expires time.Time) string {
		out, err := json.Marshal(cacheActive{Key: "acme/api/go", Generation: "gen", Handle: handle, Expires: expires})
		if err != nil {
			t.Fatal(err)
		}

		return string(out)
	}
	expired := record("", time.Now().Add(-time.Hour))
	c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
		out, err := f.run(ctx, bin, args)
		switch {
		case slices.Contains(args, "lock") && slices.Contains(args, "add") && err == nil:
			taken++
		case slices.Contains(args, "lock") && slices.Contains(args, "rm"):
			switch where {
			case "the release":
				clock = clock.Add(evictionLockBudget)
			case "the index's cleanup":
				// A JOB'S RECORD THAT EXPIRED MEANWHILE, which the next hold removes first.
				f.metadata[index][cacheMetaPrefix+"active.gone"] = expired
			}
		case slices.Contains(args, "image-meta") && slices.Contains(args, "list") && taken == 2:
			clock = clock.Add(evictionLockBudget)
		case removesGeneration(args):
			clock = clock.Add(longHold)
		}

		return out, err
	})
	c.clock = func() time.Time { return clock }
	c.cacheLockRetry = time.Millisecond

	held, removed, left := expiredGeneration(old, '1'), expiredGeneration(old, '2'), expiredGeneration(old, '3')
	for _, handle := range []string{held, removed, left} {
		f.addVolume(handle)
	}
	f.metadata[index] = map[string]string{cacheMetaPrefix + "active.job": record(held, time.Now().Add(time.Hour))}

	err := c.Evict(t.Context(), 7*24*time.Hour)
	if err == nil || !strings.Contains(err.Error(), "for the next eviction pass") {
		t.Fatalf("Evict = %v, want it to say its budget was spent", err)
	}
	if taken != holds {
		t.Errorf("the pass took the lock %d times, want %d", taken, holds)
	}
	if f.images[removed] || !f.images[left] || !f.images[held] {
		t.Fatalf("removed %v, left %v, held %v", !f.images[removed], f.images[left], f.images[held])
	}
	if want := strings.TrimPrefix(removed, c.cfg.CachePool+"/"); c.evictResume != want {
		t.Errorf("the next pass begins after %q, want after %q", c.evictResume, want)
	}
}

// A PASS WHOSE CONTEXT ENDS WITH WORK LEFT SAYS SO, though every hold it took was let go.
func TestAPassCancelledBetweenHoldsSaysSo(t *testing.T) {
	t.Parallel()

	// WHETHER OR NOT THE SAME RELEASE SPENT THE BUDGET.
	for _, release := range []time.Duration{0, evictionLockBudget} {
		cancelledInARelease(t, release)
	}
}

func cancelledInARelease(t *testing.T, release time.Duration) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	old := time.Now().Add(-8 * 24 * time.Hour)
	f := newCacheFake()
	clock := time.Now()
	c := evictingClient(t, f, func(runCtx context.Context, bin string, args []string) ([]byte, error) {
		out, err := f.run(runCtx, bin, args)
		switch {
		case slices.Contains(args, "lock") && slices.Contains(args, "rm"):
			cancel()
			clock = clock.Add(release)
		case removesGeneration(args):
			clock = clock.Add(longHold)
		}

		return out, err
	})
	c.clock = func() time.Time { return clock }
	f.addVolume(expiredGeneration(old, '1'))
	f.addVolume(expiredGeneration(old, '2'))

	// THE ROUNDS ALONE, since what Evict does after them reports its context's end too.
	_, err := c.evictInRounds(ctx, 7*24*time.Hour, evictionLockBudget, evictExpired, 0)
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "for the next eviction pass") != (release > 0) {
		t.Errorf("the rounds ended with %v after a release of %s, want their context's end", err, release)
	}
}

// THE LAST ATTEMPT'S OWN ERROR IS KEPT, beside who held the lock before it.
func TestALockWaitKeepsItsLastAttemptsError(t *testing.T) {
	t.Parallel()

	refused := errors.New("injected refusal")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	f := newCacheFake()
	f.lockCookie = fmt.Sprintf("billet-import-otherhost-7-deadbeefdeadbeef-%d", time.Now().Unix())
	c := cacheClient(t, f)
	c.cacheLockRetry = time.Millisecond
	attempts := 0
	c.run = func(runCtx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "lock") && slices.Contains(args, "add") {
			attempts++
			if attempts > 1 {
				cancel()

				return nil, refused
			}
		}

		return f.run(runCtx, bin, args)
	}

	err := c.withCacheLock(ctx, time.Now(), func(time.Time) error { return nil })
	if !errors.Is(err, refused) || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), f.lockCookie) {
		t.Errorf("the wait ended with %v, want the refusal, its context's end and the holder", err)
	}
}

// EVERY HOLD WRITES SOMETHING, however slow reading the index is, and keys already as the
// plan has them cost no hold: a pass's last keys are otherwise never reached.
func TestMarkingWithASlowIndexReachesTheLastKey(t *testing.T) {
	t.Parallel()

	const last = "acme/api/sticky-ref/99/npm"

	f := newCacheFake()
	idle := time.Now().UTC().Add(-2 * time.Hour)
	c := cacheClient(t, f)
	for i := range 20 {
		quotaGeneration(t, f, c, fmt.Sprintf("acme/api/sticky-ref/%02d/npm", i), idle, i+1)
	}
	quotaGeneration(t, f, c, last, idle, 21)

	clock := time.Now()
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "image-meta") && slices.Contains(args, "list") {
			clock = clock.Add(longHold + time.Second)
		}

		return f.run(ctx, bin, args)
	}
	c.clock = func() time.Time { return clock }
	c.cacheLockRetry = time.Millisecond

	marked, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, []QuotaMark{{Key: last, LastUsed: idle}})
	if err != nil || !slices.Equal(marked, []string{last}) || !quotaMarked(t, f, c, pointerKey(last)) {
		t.Fatalf("SetQuotaMarks = %v, %v, want the last key marked", marked, err)
	}
}
