package ceph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

// A SWEEP THAT WAITS FOR ITS TURN AT EVERY HOLD ENDS BY THE CLOCK, whatever its budget has left:
// pressure's turn comes after it, and the pool can run short of room while it runs.
func TestASupersededSweepEndsByTheClock(t *testing.T) {
	t.Parallel()

	const removal, wait, generations = 2 * time.Second, 10 * time.Second, 200

	now := time.Now().UTC()
	clock := now
	f := newCacheFake()
	c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
		switch {
		case removesGeneration(args):
			clock = clock.Add(removal)
		case slices.Contains(args, "lock") && slices.Contains(args, "add"):
			clock = clock.Add(wait)
		}

		return f.run(ctx, bin, args)
	})
	c.clock = func() time.Time { return clock }
	c.cacheLockRetry = time.Microsecond

	const key = "acme/api/go"
	record := func(handle string, used time.Time) cachePointer {
		return cachePointer{Key: key, Generation: handle, Handle: handle, UsedAt: used, RetentionHours: 7 * 24}
	}
	current := expiredGeneration(now, 'a')
	f.addVolume(current)
	setIndexRecord(t, f, c, pointerKey(key), record(current, now))
	for i := range generations {
		used := now.Add(-3*time.Hour + time.Duration(i)*time.Second)
		handle := expiredGeneration(used, 'b')
		f.addVolume(handle)
		setIndexRecord(t, f, c, generationKey(key, handle), record(handle, used))
	}

	if err := c.EvictSuperseded(t.Context()); err != nil {
		t.Fatalf("EvictSuperseded: %v", err)
	}
	if took := clock.Sub(now); took < supersededSweepLimit || took > supersededSweepLimit+wait+removal {
		t.Errorf("the sweep took %s, want it over at %s and the hold in hand", took, supersededSweepLimit)
	}
	if f.countCalls("trash", "mv") == 0 || c.sweepResume == "" {
		t.Error("the sweep took nothing, or does not say where the next begins")
	}
}

// A PRESSURE PASS ITS BUDGET ENDED SAYS SO, so another follows it though it took nothing; one that
// tried everything does not.
func TestAPressurePassSaysItsBudgetEndedIt(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		refusal time.Duration
		want    bool
	}{"its budget spent": {refusal: pressureSweepBudget / 4, want: true}, "everything tried": {refusal: time.Second}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, c, handles := evictToFake(t, 16)
			f.dfAnswer = func() string {
				return `{"pools":[{"name":"billet-cache","stats":{"percent_used":0.9}}]}`
			}
			clock := time.Now()
			tried := 0
			c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
				if removesGeneration(args) {
					tried++
					clock = clock.Add(tc.refusal)

					return nil, errors.New("signal: killed")
				}

				return f.run(ctx, bin, args)
			}
			c.clock, c.cacheLockRetry = func() time.Time { return clock }, time.Microsecond

			report, _ := c.EvictUnderPressure(t.Context())
			if report.Evicted != 0 || report.CutShort != tc.want {
				t.Errorf("EvictUnderPressure = %+v, want nothing taken and cut short %v", report, tc.want)
			}
			if (tried == len(handles)) == tc.want {
				t.Errorf("it tried %d of %d", tried, len(handles))
			}
		})
	}
}

// A MARK TO WITHDRAW GOES BEFORE ANY TO MAKE, wherever its key sorts: a pass its budget ended would
// leave it for the full pass, which removes what is marked.
func TestAMarkIsWithdrawnBeforeAnyIsMade(t *testing.T) {
	t.Parallel()

	const back = "acme/api/sticky-ref/z/npm"

	f := newCacheFake()
	idle := time.Now().UTC().Add(-2 * time.Hour)
	c, _ := quotaClock(t, f, time.Second, 0)
	quotaGeneration(t, f, c, back, idle, 1000)
	if marked, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"},
		[]QuotaMark{{Key: back, LastUsed: idle}}); err != nil || !slices.Equal(marked, []string{back}) {
		t.Fatalf("SetQuotaMarks = %v, %v", marked, err)
	}

	var take []QuotaMark
	for i := range int(quotaMarkBudget / time.Second) {
		key := fmt.Sprintf("acme/api/sticky-ref/%02d/npm", i)
		quotaGeneration(t, f, c, key, idle, i+1)
		take = append(take, QuotaMark{Key: key, LastUsed: idle})
	}
	if _, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, take); !errors.Is(err, ErrQuotaMarkBudget) {
		t.Fatalf("SetQuotaMarks = %v, want its budget spent", err)
	}
	if quotaMarked(t, f, c, pointerKey(back)) || quotaMarked(t, f, c, generationKey(back, "g1000")) {
		t.Error("a key back within its quota is still marked")
	}
}

// A HOLD THAT IS SPENT BEGINS NO OTHER READ: the list of images is a command of its own, with a
// bound of its own, after the index's records.
func TestASpentHoldDoesNotListTheImages(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	f := newCacheFake()
	clock := now
	spent, listed := false, 0
	c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
		switch {
		case slices.Contains(args, "image-meta") && slices.Contains(args, "remove") &&
			slices.ContainsFunc(args, func(a string) bool { return a == pointerKey("acme/api/gone") }):
			spent, clock = true, clock.Add(2*upkeepYieldAfter)
		case slices.Contains(args, "lock") && slices.Contains(args, "rm"):
			spent = false
		case spent && slices.Contains(args, "ls") && !slices.Contains(args, "lock"):
			listed++
		}

		return f.run(ctx, bin, args)
	})
	c.clock, c.cacheLockRetry = func() time.Time { return clock }, time.Microsecond
	old := now.Add(-30 * 24 * time.Hour)
	setIndexRecord(t, f, c, pointerKey("acme/api/gone"), cachePointer{Key: "acme/api/gone", Generation: "g",
		Handle: expiredGeneration(old, 'a'), UsedAt: old, RetentionHours: 1})

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict: %v", err)
	}
	if !clock.After(now) {
		t.Fatal("the pointer was never removed, so the test proves nothing")
	}
	if listed != 0 {
		t.Errorf("the hold listed the images %d time(s) after it was spent", listed)
	}
}
