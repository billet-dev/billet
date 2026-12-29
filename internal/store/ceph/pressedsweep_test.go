package ceph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// A SUPERSEDED SWEEP IS SHORT WHILE THE POOL IS PAST ITS THRESHOLD (#2591), its purges and their
// waits for a quiet disk included, since pressure's own turn comes after it: one took 14 minutes
// while a pool filled. With room it takes the time it needs.
func TestASupersededSweepIsShortWhileThePoolIsPressed(t *testing.T) {
	t.Parallel()

	const trashed = 10
	for name, tc := range map[string]struct {
		fill     string
		unread   bool
		deletion time.Duration
		busy     bool
		// within is the longest it may take, and least the shortest.
		within, least time.Duration
		all           bool
	}{
		"with room":          {fill: "0.5", deletion: time.Minute, within: time.Hour, least: trashed * time.Minute, all: true},
		"pressed":            {fill: "0.9", deletion: time.Minute, within: pressedSweepMax},
		"a fill nobody read": {unread: true, deletion: time.Minute, within: pressedSweepMax},
		// ONE DELETION THAT OUTLASTS THE LIMIT is stopped, and taken up by a later purge.
		"pressed, a deletion that does not end": {fill: "0.9", deletion: 20 * time.Minute, within: pressedSweepMax,
			least: pressedSweepMax},
		"pressed, a disk that is never quiet": {fill: "0.76", deletion: time.Second, busy: true,
			within: pressedSweepLimit + time.Minute},
		// NEARLY FULL, NO DISK IS WAITED FOR.
		"nearly full, a disk that is never quiet": {fill: "0.9", deletion: time.Second, busy: true,
			within: time.Minute, all: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f := newCacheFake()
				f.dfAnswer = func() string {
					return `{"pools":[{"name":"billet-cache","stats":{"percent_used":` + tc.fill + `}}]}`
				}
				c := cacheClient(t, f, withRunner(func(ctx context.Context, bin string, args []string) ([]byte, error) {
					if tc.unread && slices.Contains(args, "df") {
						return nil, errors.New("no monitors")
					}
					if slices.Contains(args, "trash") && slices.Contains(args, "rm") && !sleepFor(ctx, tc.deletion) {
						return nil, ctx.Err()
					}

					return f.run(ctx, bin, args)
				}))
				c.purgeWorkers = 1
				if tc.busy {
					c.ioPressure, c.pause = func() (float64, bool) { return 90, true }, sleepFor
				}
				for i := range trashed {
					f.trash[fmt.Sprintf("id-%d", i)] = fmt.Sprintf("billet-%08x", i)
				}

				// ONE GENERATION SUPERSEDED, which leaves the pool however long the purge would take.
				const key = "acme/api/go"
				now := time.Now().UTC()
				current, superseded := expiredGeneration(now, 'a'), expiredGeneration(now.Add(-3*time.Hour), 'b')
				for handle, used := range map[string]time.Time{current: now, superseded: now.Add(-3 * time.Hour)} {
					f.addVolume(handle)
					setIndexRecord(t, f, c, generationKey(key, handle), cachePointer{Key: key, Generation: handle,
						Handle: handle, UsedAt: used, RetentionHours: 7 * 24})
				}
				setIndexRecord(t, f, c, pointerKey(key), cachePointer{Key: key, Generation: current,
					Handle: current, UsedAt: now, RetentionHours: 7 * 24})

				began := time.Now()
				err := c.EvictSuperseded(t.Context())
				took := time.Since(began)

				if took > tc.within || took < tc.least {
					t.Errorf("the sweep took %s, want %s to %s", took, tc.least, tc.within)
				}
				if !generationRemoved(f, superseded) || !f.images[current] {
					t.Error("the superseded generation stayed, or the current one went")
				}
				if (len(f.trash) == 0) != tc.all {
					t.Errorf("the sweep left %d of %d in the trash, want all deleted %v", len(f.trash), trashed, tc.all)
				}
				// WORK LEFT FOR LATER IS NO FAILURE; a deletion stopped partway is said.
				if stopped := tc.deletion > pressedSweepMax; (err != nil) != stopped {
					t.Errorf("EvictSuperseded = %v, want an error only for a deletion it stopped", err)
				}
			})
		})
	}
}
