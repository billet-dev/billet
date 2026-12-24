package ceph

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// A GENERATION WHOSE DATA TAKES LONG TO DELETE HOLDS NO SWEEP (#2583): its deletion runs with
// the lock free and under the purge's bound, so the sweep takes every superseded one and none
// is left for the next. Ones of tens of GiB each used the sweep's whole budget and stayed.
func TestASlowDeletionHoldsNoSweep(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	clock := now
	f := newCacheFake()
	c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
		// WHAT DELETES DATA, WHICHEVER COMMAND: `rbd rm` too, which nothing runs.
		if slices.Contains(args, "rm") && !slices.Contains(args, "lock") && !slices.Contains(args, "snap") {
			clock = clock.Add(supersededSweepBudget)
		}

		return f.run(ctx, bin, args)
	})
	c.clock = func() time.Time { return clock }
	c.sweepOnward = supersededSweepBudget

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
	if clock.Sub(now) < superseded*supersededSweepBudget {
		t.Errorf("the deletions took %s, so the test timed fewer than %d", clock.Sub(now), superseded)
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
		"a clone reads it":           {stage: func(f *cacheFake) { f.parents["billet-cache/child"] = generation + "@g1" }, cloned: true},
		"a client holds it open":     {stage: func(f *cacheFake) { f.watchers[generation] = 1 }},
		"its snapshots are unread":   {verb: "snap", err: errors.New("exit status 5")},
		"its snapshots are no list":  {verb: "snap", out: "null"},
		"its watchers are unread":    {verb: "status", err: errors.New("exit status 5")},
		"its watchers are not named": {verb: "status", out: "{}"},
		"it is not billet's":         {handle: "billet-cache/by-hand"},
		"it is a writable volume":    {handle: orphanVolume(time.Now(), 'c')},
		"it is gone":                 {stage: func(f *cacheFake) { delete(f.images, generation) }, gone: true},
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
