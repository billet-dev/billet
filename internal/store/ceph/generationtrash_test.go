package ceph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// A GENERATION WHOSE DATA TAKES LONG TO DELETE HOLDS NO SWEEP (#2583): its deletion runs with
// the lock free and under the purge's bound, so the sweep takes every superseded one and none
// is left for the next. Ones of tens of GiB each used the sweep's whole budget and stayed.
func TestASlowDeletionHoldsNoSweep(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	clock := &steppedClock{at: now}
	f := newCacheFake()
	c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
		// WHAT DELETES DATA, WHICHEVER COMMAND: `rbd rm` too, which nothing runs.
		if slices.Contains(args, "rm") && !slices.Contains(args, "lock") && !slices.Contains(args, "snap") {
			clock.advance(supersededSweepBudget)
		}

		return f.run(ctx, bin, args)
	})
	c.clock = clock.now

	const key = "acme/api/go"

	record := func(handle string, used time.Time) cachePointer {
		return cachePointer{Key: key, Generation: handle, Handle: handle, UsedAt: used, RetentionHours: 7 * 24}
	}
	current := expiredGeneration(now, 'a')
	f.addVolume(current)
	setIndexRecord(t, f, c, pointerKey(key), record(current, now))
	setIndexRecord(t, f, c, generationKey(key, current), record(current, now))

	const superseded = 6

	for i := range superseded {
		used := now.Add(-3*time.Hour + time.Duration(i)*time.Second)
		handle := expiredGeneration(used, 'b')
		f.addVolume(handle)
		setIndexRecord(t, f, c, generationKey(key, handle), record(handle, used))
	}

	if err := c.EvictSuperseded(t.Context()); err != nil {
		t.Fatalf("EvictSuperseded = %v, want nothing left for the next pass", err)
	}
	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("PurgeTrash: %v", err)
	}

	if f.countCalls("trash", "mv") != superseded || !f.images[current] || len(f.trash) != 0 {
		t.Errorf("left images %v and trash %v, want the current generation alone", f.images, f.trash)
	}
	if call := trashDeletedUnderLock(f); call != "" {
		t.Errorf("%q ran under the cache lock", call)
	}
	if clock.now().Sub(now) < superseded*supersededSweepBudget {
		t.Errorf("the deletions took %s, so the test timed fewer than %d", clock.now().Sub(now), superseded)
	}
}

// ONE PURGE DELETES A GENERATION AND THEN THE WRITER IT WAS CLONED FROM, though the trash
// lists the writer first and an earlier pass found it held.
func TestAPurgeDeletesAGenerationBeforeItsWriter(t *testing.T) {
	t.Parallel()

	now := time.Now()
	f := newCacheFake()
	c := cacheClient(t, f)
	generation, writer := expiredGeneration(now, 'b'), orphanVolume(now, 'a')
	f.addVolume(generation)
	f.parents[generation] = writer + "@g1"
	f.trash["id-0-writer"] = strings.TrimPrefix(writer, "billet-cache/")

	if n, err := c.PurgeTrash(t.Context()); n != 0 || err != nil {
		t.Fatalf("PurgeTrash = %d, %v while the generation lives, want the writer held", n, err)
	}

	if err := c.removeCacheImage(t.Context(), generation); err != nil {
		t.Fatalf("removeCacheImage: %v", err)
	}
	if n, err := c.PurgeTrash(t.Context()); n != 2 || err != nil || len(f.trash) != 0 {
		t.Errorf("PurgeTrash = %d, %v, trash %v; want the generation and then its writer", n, err, f.trash)
	}
}

// A FINISHED JOB'S ROOT DISK DOES NOT WAIT FOR A GENERATION, which can take minutes to
// delete, though the trash lists the generation first.
func TestAPurgeDeletesRootDisksBeforeGenerations(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	c.purgeWorkers = 1
	f.trash["id-0-generation"] = strings.TrimPrefix(expiredGeneration(time.Now(), 'a'), "billet-cache/")
	f.trash["id-1-root"] = "billet-624131f5"

	if n, err := c.PurgeTrash(t.Context()); n != 2 || err != nil {
		t.Fatalf("PurgeTrash = %d, %v, want both deleted", n, err)
	}

	root, generation := f.callIndex("trash", "rm", "billet-cache/id-1-root"), f.callIndex("trash", "rm", "billet-cache/id-0-generation")
	if root < 0 || generation < root {
		t.Errorf("the root disk was deleted at call %d and the generation at %d, want the root disk first", root, generation)
	}
}

// ONE HELD OPEN IS KEPT, and said only once that has lasted longer than another client's
// deletion of it can, which answers the same; it goes once nothing holds it.
func TestAPurgeKeepsAGenerationHeldOpen(t *testing.T) {
	t.Parallel()

	generation := expiredGeneration(time.Now(), 'a')
	f := newCacheFake()
	c := cacheClient(t, f)
	clock := time.Now()
	c.clock = func() time.Time { return clock }
	f.trash["id-open"] = strings.TrimPrefix(generation, "billet-cache/")
	f.watchers[generation] = 1

	for _, after := range []time.Duration{0, refusedLimit - time.Minute} {
		clock = clock.Add(after)
		if n, err := c.PurgeTrash(t.Context()); n != 0 || err != nil {
			t.Fatalf("PurgeTrash = %d, %v, want it kept and nothing said yet", n, err)
		}
	}

	clock = clock.Add(2 * time.Minute)
	if n, err := c.PurgeTrash(t.Context()); n != 0 || err == nil || !strings.Contains(err.Error(), "still has watchers") {
		t.Errorf("PurgeTrash past the limit = %d, %v, want it kept and said", n, err)
	}

	f.watchers[generation] = 0

	if n, err := c.PurgeTrash(t.Context()); n != 1 || err != nil {
		t.Errorf("PurgeTrash = %d, %v once nothing holds it, want it deleted", n, err)
	}
}

// A PASS CUT SHORT WHILE IT DELETES A GENERATION keeps what it knew of the entries it did
// not reach, or the next would ask about every retired writer in the trash.
func TestAPurgeCutShortKeepsWhatItKnewOfTheRest(t *testing.T) {
	t.Parallel()

	ctx, stop := context.WithCancel(t.Context())
	defer stop()

	f := newCacheFake()
	c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "billet-cache/id-0-generation") {
			stop()
		}

		return f.run(ctx, bin, args)
	})
	writer := orphanVolume(time.Now(), 'b')
	f.trash["id-1-writer"] = strings.TrimPrefix(writer, "billet-cache/")
	f.parents["billet-cache/child"] = writer + "@g1"

	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("PurgeTrash: %v", err)
	}

	f.trash["id-0-generation"] = strings.TrimPrefix(expiredGeneration(time.Now(), 'a'), "billet-cache/")
	if _, err := c.PurgeTrash(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("PurgeTrash = %v, want its cancellation", err)
	}

	delete(f.trash, "id-0-generation")
	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("PurgeTrash: %v", err)
	}
	if asks := f.countCalls("trash", "rm", "billet-cache/id-1-writer"); asks != 1 {
		t.Errorf("the held writer was asked about %d times, want once", asks)
	}
}

// PRESSURE COUNTS NO ROOM ALREADY ON ITS WAY: what an earlier sweep left in the trash is
// deleted before the fill is read, so no cache in use goes for it.
func TestPressureReadsTheFillAfterTheTrashIsPurged(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	f.trash["id-moved"] = strings.TrimPrefix(expiredGeneration(time.Now(), 'a'), "billet-cache/")
	f.dfAnswer = func() string {
		fill := "0.6"
		if len(f.trash) > 0 {
			fill = "0.9"
		}

		return `{"pools":[{"name":"billet-cache","stats":{"percent_used":` + fill + `}}]}`
	}

	report, err := c.EvictUnderPressure(t.Context())
	if err != nil || !report.Read || report.Pressed() {
		t.Errorf("EvictUnderPressure = %+v, %v, want the pool read with its trash gone", report, err)
	}
}

// ONE READING OF THE FILL TAKES A BOUNDED NUMBER, because what it moves frees nothing until
// the trash is purged and the fill read again.
func TestPressureTakesABoundedNumberOnOneReading(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	f.poolFill = 0.9
	c := cacheClient(t, f)
	f.freshVolume(time.Now().UTC())

	for i := range pressureSweepLimit + 6 {
		used := time.Now().UTC().Add(-72*time.Hour + time.Duration(i)*time.Minute)
		handle := expiredGeneration(used, 'a')
		f.addVolume(handle)
		f.metadata[handle] = map[string]string{cacheMetaPrefix + "used_at": used.Format(time.RFC3339Nano)}
		record := cachePointer{Key: fmt.Sprintf("acme/api/%d", i), Generation: "gen-" + handle, Handle: handle,
			UsedAt: used, RetentionHours: 7 * 24}
		setIndexRecord(t, f, c, pointerKey(record.Key), record)
		setIndexRecord(t, f, c, generationKey(record.Key, record.Generation), record)
	}

	report, err := c.EvictUnderPressure(t.Context())
	if err != nil || report.Evicted != pressureSweepLimit {
		t.Errorf("EvictUnderPressure = %+v, %v, want %d taken", report, err, pressureSweepLimit)
	}
}

// registryUnread makes the discard registry unreadable, so a purge deletes nothing.
func registryUnread(c *Client) {
	run := c.run
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.ContainsFunc(args, func(arg string) bool { return strings.Contains(arg, discardsImage) }) {
			return nil, cacheExitError{code: 5, message: "rbd: unread"}
		}

		return run(ctx, bin, args)
	}
}

// refuse makes the deletion of a trashed generation answer an exit status.
func refuse(f *cacheFake, c *Client, code int) {
	f.trash["id-moved"] = strings.TrimPrefix(expiredGeneration(time.Now(), 'b'), "billet-cache/")
	run := c.run
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "rm") && slices.Contains(args, "billet-cache/id-moved") {
			return nil, cacheExitError{code: code, message: "rbd: delete error"}
		}

		return run(ctx, bin, args)
	}
}

// PRESSURE EVICTS NOTHING WHILE WHAT IT REMOVES IS NOT DELETED, or it would take cache after
// cache and free nothing. One generation that nothing will delete soon does not hold it back:
// one a clone reads, and past refusedLimit one held open, or refused while others are deleted.
func TestPressureWaitsForWhatItRemovedToBeDeleted(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		stage func(f *cacheFake, c *Client)
		// atOnce and later are whether it evicts now, and past the limit.
		atOnce, later bool
		// deletes puts another generation in the trash before the last sweep.
		deletes bool
		// unread says it cannot tell what is deleted.
		unread bool
	}{
		"nothing can be purged":              {stage: func(_ *cacheFake, c *Client) { registryUnread(c) }, unread: true},
		"a clone reads one":                  {stage: func(f *cacheFake, c *Client) { refuse(f, c, 39) }, atOnce: true, later: true},
		"one is held open":                   {stage: func(f *cacheFake, c *Client) { refuse(f, c, 16) }, later: true},
		"nothing that is tried is deleted":   {stage: func(f *cacheFake, c *Client) { refuse(f, c, 5) }},
		"one is refused and another deleted": {stage: func(f *cacheFake, c *Client) { refuse(f, c, 5) }, deletes: true, later: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, c, handles := evictToFake(t, 3)
			f.dfAnswer = nil
			f.poolFill = 0.9
			clock := time.Now()
			c.clock = func() time.Time { return clock }
			tc.stage(f, c)

			want := func(when string, evicts bool) {
				t.Helper()

				report, err := c.EvictUnderPressure(t.Context())
				taken := 0
				if evicts {
					taken = len(handles)
				}
				if err != nil && !evicts || !report.Pressed() || report.Evicted != taken || (report.Deferred == nil) != evicts {
					t.Fatalf("%s EvictUnderPressure = %+v, %v, want %d taken", when, report, err, taken)
				}
				// PENDING IS NOT COULD-NOT-TELL, which the node says each time.
				if pending := errors.Is(report.Deferred, ErrNotDeletedYet); pending != (!evicts && !tc.unread) {
					t.Errorf("%s it waits for %v, want that said to be pending %t", when, report.Deferred, !evicts && !tc.unread)
				}
			}

			want("at first", tc.atOnce)
			if tc.atOnce {
				return
			}
			clock = clock.Add(refusedLimit - time.Minute)
			want("inside the limit", false)
			clock = clock.Add(2 * time.Minute)
			if tc.deletes {
				f.trash["id-other"] = strings.TrimPrefix(expiredGeneration(clock, 'c'), "billet-cache/")
			}
			want("past the limit", tc.later)
		})
	}
}

// ONE REFUSED BEFORE IS TRIED AFTER THE REST, which a pass's budget may otherwise never reach.
func TestAPurgeTriesARefusedGenerationLast(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	c.purgeWorkers = 1
	refused := expiredGeneration(time.Now(), 'a')
	f.trash["id-0"] = strings.TrimPrefix(refused, "billet-cache/")
	f.watchers[refused] = 1

	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("PurgeTrash: %v", err)
	}
	f.trash["id-1"] = strings.TrimPrefix(expiredGeneration(time.Now(), 'b'), "billet-cache/")
	f.calls = nil
	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("PurgeTrash: %v", err)
	}
	if again, fresh := f.callIndex("trash", "rm", "billet-cache/id-0"), f.callIndex("trash", "rm", "billet-cache/id-1"); fresh < 0 || again < fresh {
		t.Errorf("the refused one was tried at call %d and the new one at %d, want it last", again, fresh)
	}
}

// THE FILL IS READ ONLY ONCE CEPH'S STATISTICS CAN SHOW WHAT THE PURGE DELETED.
func TestPressureLetsAPurgeSettleBeforeItReadsTheFill(t *testing.T) {
	t.Parallel()

	f, c, _ := evictToFake(t, 3)
	c.evictSettle = 50 * time.Millisecond
	f.trash["id-moved"] = strings.TrimPrefix(expiredGeneration(time.Now(), 'b'), "billet-cache/")

	var deleted time.Time
	run := c.run
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		out, err := run(ctx, bin, args)
		if slices.Contains(args, "billet-cache/id-moved") {
			deleted = time.Now()
		}

		return out, err
	}
	f.dfAnswer = func() string {
		fill := "0.9"
		if !deleted.IsZero() && time.Since(deleted) >= 40*time.Millisecond {
			fill = "0.5"
		}

		return `{"pools":[{"name":"billet-cache","stats":{"percent_used":` + fill + `}}]}`
	}

	if report, err := c.EvictUnderPressure(t.Context()); err != nil || !report.Read || report.Pressed() {
		t.Errorf("EvictUnderPressure = %+v, %v, want the fill read once the deletion shows", report, err)
	}
}

// AND ONLY ONCE THEY CAN SHOW WHAT THE LAST PASS TOOK, though its own purges deleted it all and
// left this one nothing: read at once, the fill would cost another pass of caches.
func TestPressureLetsItsLastPassSettleBeforeItReadsTheFill(t *testing.T) {
	t.Parallel()

	f, c, _ := evictToFake(t, 3)
	c.evictSettle = 50 * time.Millisecond

	f.dfAnswer = func() string { return `{"pools":[{"name":"billet-cache","stats":{"percent_used":0.9}}]}` }

	first, err := c.EvictUnderPressure(t.Context())
	if err != nil || first.Evicted == 0 {
		t.Fatalf("EvictUnderPressure = %+v, %v, want the first pass to take something", first, err)
	}
	clear(f.trash)

	ended := time.Now()
	f.dfAnswer = func() string {
		fill := "0.9"
		if time.Since(ended) >= 40*time.Millisecond {
			fill = "0.5"
		}

		return `{"pools":[{"name":"billet-cache","stats":{"percent_used":` + fill + `}}]}`
	}
	if report, err := c.EvictUnderPressure(t.Context()); err != nil || !report.Read || report.Pressed() {
		t.Errorf("EvictUnderPressure = %+v, %v, want the fill read once the last pass shows", report, err)
	}
}

// GENERATIONS TAKE A BOUNDED PART OF A PURGE, so what else is in the trash is asked about in
// the same pass, and the next takes them up.
func TestAPurgeStopsStartingGenerationsAtItsBudget(t *testing.T) {
	t.Parallel()

	clock := &steppedClock{at: time.Now()}
	f := newCacheFake()
	c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "billet-cache/id-0") || slices.Contains(args, "billet-cache/id-root") {
			clock.advance(generationPurgeBudget)
		}

		return f.run(ctx, bin, args)
	})
	c.purgeWorkers = 1
	c.clock = clock.now
	// THREE, since the feeder has handed the second over by the time the first has ended.
	for i, nonce := range []byte{'a', 'b', 'c'} {
		f.trash[fmt.Sprintf("id-%d", i)] = strings.TrimPrefix(expiredGeneration(clock.now(), nonce), "billet-cache/")
	}
	f.trash["id-writer"] = strings.TrimPrefix(orphanVolume(clock.now(), 'd'), "billet-cache/")
	// THE BUDGET IS THE GENERATIONS' OWN: a root disk that takes as long leaves it whole.
	f.trash["id-root"] = "billet-624131f5"

	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("PurgeTrash: %v", err)
	}
	if _, left := f.trash["id-0"]; left {
		t.Error("the root disk's deletion spent the generations' budget")
	}
	if _, left := f.trash["id-2"]; !left {
		t.Error("a generation was started past the budget")
	}
	if _, left := f.trash["id-writer"]; left {
		t.Error("the writer was not reached")
	}

	if _, err := c.PurgeTrash(t.Context()); err != nil || len(f.trash) != 0 {
		t.Errorf("the next pass = %v and left %v, want the rest deleted", err, f.trash)
	}
}

// A GENERATION ANOTHER CLIENT DELETED FREES ITS WRITER TOO.
func TestAGenerationDeletedElsewhereMakesItsWriterDue(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "billet-cache/id-generation") {
			delete(f.trash, "id-generation")
			delete(f.parents, "billet-cache/child")

			return nil, cacheExitError{code: enoent, message: "rbd: (2) No such file or directory"}
		}

		return f.run(ctx, bin, args)
	})
	writer := orphanVolume(time.Now(), 'b')
	f.trash["id-writer"] = strings.TrimPrefix(writer, "billet-cache/")
	f.parents["billet-cache/child"] = writer + "@g1"

	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("PurgeTrash: %v", err)
	}
	f.trash["id-generation"] = strings.TrimPrefix(expiredGeneration(time.Now(), 'a'), "billet-cache/")
	for range 2 {
		if _, err := c.PurgeTrash(t.Context()); err != nil {
			t.Fatalf("PurgeTrash: %v", err)
		}
	}
	if len(f.trash) != 0 {
		t.Errorf("the freed writer is still in the trash: %v", f.trash)
	}
}

// AN EVICTION TO A GOAL TAKES NO STEP ON A READING THAT COUNTS THE LAST ONE'S.
func TestAnEvictionToAGoalWaitsForItsStepToBeDeleted(t *testing.T) {
	t.Parallel()

	f, c, _ := evictToFake(t, 12)
	// WHAT IS IN THE TRASH IS STILL COUNTED.
	answer := f.dfAnswer
	f.dfAnswer = func() string {
		if len(f.trash) > 0 {
			return `{"pools":[{"name":"billet-cache","stats":{"percent_used":0.6,"stored":1}}]}`
		}

		return answer()
	}
	refused := 0
	run := c.run
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "trash") && slices.Contains(args, "rm") && refused < 2*evictToStepLimit {
			refused++

			return nil, cacheExitError{code: 16, message: "rbd: error: image still has watchers"}
		}

		return run(ctx, bin, args)
	}

	report, err := c.EvictTo(t.Context(), EvictGoal{Fill: 0.3})
	if err != nil || !report.Met || report.Evicted != evictToStepLimit {
		t.Errorf("EvictTo = %+v, %v, want one step of %d, deleted at last", report, err, evictToStepLimit)
	}

	// ONE IN THE TRASH BEFORE IT BEGAN IS NOT WAITED FOR.
	f, c, handles := evictToFake(t, 3)
	f.dfAnswer = nil
	f.poolFill = 0.9
	refuse(f, c, 16)
	if report, err := c.EvictTo(t.Context(), EvictGoal{Fill: 0.3}); err != nil || report.Evicted != len(handles) ||
		!strings.Contains(report.Stopped, "nothing more could be taken") {
		t.Errorf("EvictTo beside one held open = %+v, %v, want every other taken", report, err)
	}

	_, c, _ = evictToFake(t, 12)
	registryUnread(c)

	report, err = c.EvictTo(t.Context(), EvictGoal{Fill: 0.1})
	if report.Met || report.Evicted > evictToStepLimit || !errors.Is(err, errNothingPurged) ||
		!strings.Contains(report.Stopped, "not deleted yet") {
		t.Errorf("EvictTo with nothing purged = %+v, %v, want it stopped after one step", report, err)
	}
}

// WHAT CANNOT BE PROVED FREE STAYS IN THE POOL: `rbd trash mv` refuses nothing itself.
func TestAGenerationIsMovedOnlyOnProofNothingReadsIt(t *testing.T) {
	t.Parallel()

	generation := expiredGeneration(time.Now(), 'a')

	for name, tc := range map[string]struct {
		handle string
		stage  func(f *cacheFake)
		// verb is the command that answers out and err in rbd's place.
		verb string
		out  string
		err  error
		// cloned wants the refusal a caller waits out, never one it reports.
		cloned bool
		gone   bool
	}{
		"a clone in the trash reads it": {stage: func(f *cacheFake) { f.parents["billet-cache/child"] = generation + "@g1" }, cloned: true},
		"a client holds it open":        {stage: func(f *cacheFake) { f.watchers[generation] = 1 }},
		"its clones are unread":         {verb: "children", err: errors.New("exit status 5")},
		"its clones are no list":        {verb: "children", out: "null"},
		"its watchers are unread":       {verb: "status", err: errors.New("exit status 5")},
		"its watchers are not named":    {verb: "status", out: "{}"},
		"it is not billet's":            {handle: "billet-cache/by-hand"},
		"it is a writable volume":       {handle: orphanVolume(time.Now(), 'c')},
		"it is gone":                    {stage: func(f *cacheFake) { delete(f.images, generation) }, gone: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheFake()
			c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
				if tc.verb != "" && slices.Contains(args, tc.verb) {
					return []byte(tc.out), tc.err
				}

				return f.run(ctx, bin, args)
			})
			handle := generation
			if tc.handle != "" {
				handle = tc.handle
			}
			f.addVolume(handle)
			if tc.stage != nil {
				tc.stage(f)
			}

			err := c.removeCacheImage(t.Context(), handle)
			if (err == nil) != tc.gone || isImageNotEmpty(err) != tc.cloned {
				t.Errorf("removeCacheImage = %v, want gone %v, still cloned %v", err, tc.gone, tc.cloned)
			}
			if f.countCalls("trash", "mv") != 0 {
				t.Error("it was moved to the trash")
			}
		})
	}
}

// steppedClock is a clock a command's stand-in advances while the client under test reads it, which
// its purge does from several goroutines.
type steppedClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *steppedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.at
}

func (c *steppedClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.at = c.at.Add(d)
}

// THE FILL SETTLES AFTER A SUPERSEDED SWEEP THAT TOOK SOMETHING TOO, whose own purge deleted it,
// or pressure would take current caches for room already made.
func TestPressureLetsASweepSettleBeforeItReadsTheFill(t *testing.T) {
	t.Parallel()

	const key = "acme/api/go"

	now := time.Now().UTC()
	f := newCacheFake()
	f.dfAnswer = func() string { return `{"pools":[{"name":"billet-cache","stats":{"percent_used":0.9}}]}` }
	c := evictingClient(t, f, f.run)
	c.evictSettle = 50 * time.Millisecond

	current, superseded := expiredGeneration(now, 'a'), expiredGeneration(now.Add(-3*time.Hour), 'b')
	for handle, used := range map[string]time.Time{current: now, superseded: now.Add(-3 * time.Hour)} {
		f.addVolume(handle)
		setIndexRecord(t, f, c, generationKey(key, handle),
			cachePointer{Key: key, Generation: handle, Handle: handle, UsedAt: used, RetentionHours: 7 * 24})
	}
	setIndexRecord(t, f, c, pointerKey(key),
		cachePointer{Key: key, Generation: current, Handle: current, UsedAt: now, RetentionHours: 7 * 24})

	if err := c.EvictSuperseded(t.Context()); err != nil || f.images[superseded] || len(f.trash) != 0 {
		t.Fatalf("EvictSuperseded = %v, trash %v, want the superseded one deleted", err, f.trash)
	}

	ended := time.Now()
	if report, err := c.EvictUnderPressure(t.Context()); err != nil || !report.Read {
		t.Fatalf("EvictUnderPressure = %+v, %v", report, err)
	}
	if took := time.Since(ended); took < c.evictSettle {
		t.Errorf("pressure read the fill within %s of the sweep, want %s", took, c.evictSettle)
	}
}

// A DELETION STOPPED PARTWAY MAY HAVE LANDED, and no later listing says so: the next purge asks
// about the writer it was cloned from. One whose writer nobody could name makes no other due.
func TestAStoppedDeletionLeavesItsWriterDue(t *testing.T) {
	t.Parallel()

	for name, unread := range map[string]bool{"its writer known": false, "its writer unread": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			now := time.Now()
			f := newCacheFake()
			cut, stop := context.WithCancel(t.Context())
			c := cacheClient(t, f, withRunner(func(ctx context.Context, bin string, args []string) ([]byte, error) {
				if unread && slices.Contains(args, "info") && slices.Contains(args, "--image-id") {
					return nil, errors.New("no monitors")
				}

				out, err := f.run(ctx, bin, args)
				if err == nil && slices.Contains(args, "trash") && slices.Contains(args, "rm") && cut.Err() == nil {
					stop()

					return nil, context.Canceled
				}

				return out, err
			}))
			generation, writer := expiredGeneration(now, 'b'), orphanVolume(now, 'a')
			f.addVolume(generation)
			f.parents[generation] = writer + "@g1"
			f.trash["id-0-writer"] = strings.TrimPrefix(writer, "billet-cache/")

			if n, err := c.PurgeTrash(t.Context()); n != 0 || err != nil {
				t.Fatalf("PurgeTrash = %d, %v while the generation lives, want the writer held", n, err)
			}
			if err := c.removeCacheImage(t.Context(), generation); err != nil {
				t.Fatalf("removeCacheImage: %v", err)
			}

			removals := c.cacheRemovals.Load()
			if _, err := c.PurgeTrash(cut); err == nil || cut.Err() == nil || len(f.trash) != 1 {
				t.Fatalf("PurgeTrash = %v, trash %v, want it stopped as the generation went", err, f.trash)
			}
			if c.cacheRemovals.Load() != removals {
				t.Error("a stopped deletion made every held entry due")
			}

			if _, err := c.PurgeTrash(t.Context()); err != nil || (len(f.trash) == 0) == unread {
				t.Errorf("the next purge = %v, trash %v, want the writer asked about %v", err, f.trash, !unread)
			}
		})
	}
}
