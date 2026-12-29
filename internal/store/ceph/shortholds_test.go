package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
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
		tries   int
		want    bool
	}{
		"its budget spent": {refusal: pressureSweepBudget / 4, tries: 4, want: true},
		// MORE FAILURES THAN ONE ERROR NAMES, and the budget is still told from them.
		"its budget spent on many": {refusal: pressureSweepBudget / 12, tries: 12, want: true},
		"everything tried":         {refusal: time.Second, tries: 16},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, c, handles := evictToFake(t, 16)
			f.dfAnswer = func() string {
				return `{"pools":[{"name":"billet-cache","stats":{"percent_used":0.9}}]}`
			}
			clock := time.Now()
			tried, first := 0, ""
			c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
				if removesGeneration(args) {
					tried++
					if i := slices.IndexFunc(handles, func(h string) bool { return slices.Contains(args, h) }); first == "" && i >= 0 {
						first = handles[i]
					}
					clock = clock.Add(tc.refusal)

					return nil, errors.New("signal: killed")
				}

				return f.run(ctx, bin, args)
			}
			c.clock, c.cacheLockRetry = func() time.Time { return clock }, time.Microsecond

			report, err := c.EvictUnderPressure(t.Context())
			if err == nil || report.Evicted != 0 || report.CutShort != tc.want {
				t.Errorf("EvictUnderPressure = %+v, %v, want nothing taken, its refusals said and cut short %v",
					report, err, tc.want)
			}
			if tried != tc.tries {
				t.Errorf("it tried %d of %d, want %d", tried, len(handles), tc.tries)
			}
			if !tc.want {
				return
			}

			// THE NEXT PASS BEGINS AFTER THEM.
			first = ""
			if _, err := c.EvictUnderPressure(t.Context()); err == nil || first != handles[tc.tries] {
				t.Errorf("the next pass began at %q (%v), want %q", first, err, handles[tc.tries])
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

// A PRESSURE PASS THAT TRIED NOTHING IS NOT CUT SHORT, though its budget ended it: the next would
// begin where it did, at the same pointer whose removal fails.
func TestAPressurePassThatTriedNothingIsNotCutShort(t *testing.T) {
	t.Parallel()

	f, c, _ := evictToFake(t, 4)
	f.dfAnswer = func() string { return `{"pools":[{"name":"billet-cache","stats":{"percent_used":0.9}}]}` }
	clock := time.Now()
	failed := 0
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "image-meta") && slices.Contains(args, "remove") &&
			slices.Contains(args, pointerKey("acme/api/gone")) {
			failed++
			clock = clock.Add(pressureSweepBudget)

			return nil, errors.New("signal: killed")
		}

		return f.run(ctx, bin, args)
	}
	c.clock, c.cacheLockRetry = func() time.Time { return clock }, time.Microsecond
	old := clock.Add(-30 * 24 * time.Hour)
	setIndexRecord(t, f, c, pointerKey("acme/api/gone"), cachePointer{Key: "acme/api/gone", Generation: "g",
		Handle: expiredGeneration(old, 'f'), UsedAt: old, RetentionHours: 1})

	report, err := c.EvictUnderPressure(t.Context())
	if failed != 1 || err == nil || report.Evicted != 0 || report.CutShort {
		t.Errorf("EvictUnderPressure = %+v, %v after %d failed pointer removals, want it ended and not cut short",
			report, err, failed)
	}
}

// A SWEEP STOPS WAITING FOR THE LOCK WHEN ITS TIME IS UP, however long another node keeps it: its
// own time, which its earlier holds used too, and the next begins after what they judged.
func TestASupersededSweepStopsWaitingByTheClock(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		f := newCacheFake()
		run := slowStore(f, 10*time.Second, 0)
		c, elsewhere := evictingClient(t, f, run), evictingClient(t, f, run)
		const key = "acme/api/go"
		setIndexRecord(t, f, c, pointerKey(key), cachePointer{Key: key, Generation: "g", Handle: "billet-cache/current",
			UsedAt: now, RetentionHours: 7 * 24})
		var handles []string
		for i := range 5 {
			used := now.Add(-3*time.Hour + time.Duration(i)*time.Second)
			handle := expiredGeneration(used, 'b')
			f.addVolume(handle)
			setIndexRecord(t, f, c, generationKey(key, handle), cachePointer{Key: key, Generation: handle, Handle: handle,
				UsedAt: used, RetentionHours: 7 * 24})
			handles = append(handles, handle)
		}

		var all sync.WaitGroup
		began := time.Now()
		// ASKED DURING THE FIRST HOLD, so it has the lock from the gap after it.
		all.Go(func() {
			time.Sleep(time.Second)
			if err := elsewhere.withCacheLock(cloningFor(t.Context(), "elsewhere"), time.Now(), func(time.Time) error {
				time.Sleep(supersededSweepLimit + time.Minute)

				return nil
			}); err != nil {
				t.Errorf("elsewhere: %v", err)
			}
		})
		if err := c.EvictSuperseded(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("EvictSuperseded = %v, want its wait's end said", err)
		}
		if took := time.Since(began); took < supersededSweepLimit || took > supersededSweepLimit+5*time.Second {
			t.Errorf("the sweep took %s, want %s", took, supersededSweepLimit)
		}
		if f.images[handles[0]] || !f.images[handles[1]] || "billet-cache/"+c.sweepResume != handles[0] {
			t.Errorf("the sweep left %v and resumes after %q, want the first alone taken", f.images, c.sweepResume)
		}
		all.Wait()
	})
}

// NOTHING IS MARKED BY A PASS THAT COULD NOT WITHDRAW, not even the key an earlier hold left half
// marked, which has a budget of its own to finish in.
func TestAPassThatCouldNotWithdrawMarksNothing(t *testing.T) {
	t.Parallel()

	const back, half = "acme/api/sticky-ref/z/npm", "acme/api/sticky-ref/a/npm"

	f := newCacheFake()
	idle := time.Now().UTC().Add(-2 * time.Hour)
	c, _ := quotaClock(t, f, time.Second, 0)
	quotaGeneration(t, f, c, back, idle, 1)
	if _, err := c.SetQuotaMarks(t.Context(), []string{"acme/api/"}, []QuotaMark{{Key: back, LastUsed: idle}}); err != nil {
		t.Fatal(err)
	}
	quotaGeneration(t, f, c, half, idle, 2)
	name := generationKey(half, "g2")
	var record cachePointer
	if err := json.Unmarshal([]byte(f.metadata[c.cacheIndex()][name]), &record); err != nil {
		t.Fatal(err)
	}
	record.Expired = true
	setIndexRecord(t, f, c, name, record)

	pass := quotaMarkPass{wanted: map[string]time.Time{half: idle}, inScope: func(string) bool { return true },
		spent: quotaMarkBudget, writing: half}
	if err := c.applyQuotaMarks(t.Context(), c.clock(), &pass); !errors.Is(err, ErrQuotaMarkBudget) {
		t.Errorf("applyQuotaMarks = %v, want its budget spent", err)
	}
	if quotaMarked(t, f, c, pointerKey(half)) || slices.Contains(pass.marked, half) {
		t.Errorf("it marked a key while another waited to be withdrawn, and answered %v", pass.marked)
	}
}

// PRESSURE THAT CAN TAKE NOTHING MAKES ONE ROUND: every generation is tried once, over as many
// passes as the budget needs, and the pass after them finds nothing left and is not cut short.
func TestPressureThatCanTakeNothingMakesOneRound(t *testing.T) {
	t.Parallel()

	for name, held := range map[string]bool{"each removal fails": false, "a child reads each": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, c, handles := evictToFake(t, 16)
			f.dfAnswer = func() string {
				return `{"pools":[{"name":"billet-cache","stats":{"percent_used":0.9}}]}`
			}
			clock := time.Now()
			tries := map[string]int{}
			c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
				i := slices.IndexFunc(handles, func(h string) bool { return slices.Contains(args, h) })
				if i >= 0 && (held && slices.Contains(args, "children") || !held && removesGeneration(args)) {
					tries[handles[i]]++
					clock = clock.Add(pressureSweepBudget / 4)
					if held {
						return []byte(`[{"pool":"billet-cache","image":"cache-v-1","id":"3f4f","trash":true}]`), nil
					}

					return nil, errors.New("signal: killed")
				}

				return f.run(ctx, bin, args)
			}
			c.clock, c.cacheLockRetry = func() time.Time { return clock }, time.Microsecond

			passes := 0
			for {
				report, err := c.EvictUnderPressure(t.Context())
				passes++
				if err == nil && report.CutShort {
					t.Fatalf("pass %d was cut short and says nothing of it", passes)
				}
				if report.Evicted != 0 || !report.Pressed() {
					t.Fatalf("pass %d = %+v, want the pool pressed and nothing taken", passes, report)
				}
				if !report.CutShort {
					break
				}
				if passes > len(handles) {
					t.Fatalf("pressure still goes round after %d passes", passes)
				}
			}
			for _, handle := range handles {
				if tries[handle] != 1 {
					t.Errorf("%s was tried %d time(s) in %d passes, want once", handle, tries[handle], passes)
				}
			}
			if passes < 4 {
				t.Errorf("the round took %d pass(es), so no budget ended one", passes)
			}
		})
	}
}

// A LOCK TAKEN AS THE SWEEP'S TIME RAN OUT, WHOSE RELEASE THEN FAILS, IS SAID TO BE IN DOUBT, so nothing
// else of the pass runs beside it; one whose release answered is not.
func TestALockTakenAsTheSweepsTimeEndsIsSaidToBeInDoubt(t *testing.T) {
	t.Parallel()

	for name, refused := range map[string]bool{"its release fails": true, "its release answers": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				now := time.Now().UTC()
				f := newCacheFake()
				run := slowStore(f, 0, 0)
				refusal := errors.New("rbd did not answer")
				late := false
				c := evictingClient(t, f, func(ctx context.Context, bin string, args []string) ([]byte, error) {
					switch {
					case !slices.Contains(args, "lock"):
					case slices.Contains(args, "rm") && late && refused:
						return nil, refusal
					case slices.Contains(args, "add"):
						out, err := run(ctx, bin, args)
						if err != nil {
							return out, err
						}
						// COMMITTED, AND ITS ANSWER LOST to the sweep's end.
						late = true
						<-ctx.Done()

						return nil, ctx.Err()
					}

					return run(ctx, bin, args)
				})
				elsewhere := evictingClient(t, f, run)
				f.addVolume(expiredGeneration(now, 'a'))

				var all sync.WaitGroup
				all.Go(func() {
					if err := elsewhere.withCacheLock(cloningFor(t.Context(), "elsewhere"), time.Now(),
						func(time.Time) error {
							time.Sleep(supersededSweepLimit - 5*time.Second)

							return nil
						}); err != nil {
						t.Errorf("elsewhere: %v", err)
					}
				})
				time.Sleep(time.Second)

				err := c.EvictSuperseded(t.Context())
				all.Wait()
				if !late || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("EvictSuperseded = %v, want its time over with the lock just taken (%v)", err, late)
				}
				if errors.Is(err, ErrCacheLockMayBeHeld) != refused || errors.Is(err, refusal) != refused {
					t.Errorf("EvictSuperseded = %v, want the lock in doubt %v", err, refused)
				}
				if (f.lockCookie != "") != refused {
					t.Errorf("the lock is held by %q, want it held %v", f.lockCookie, refused)
				}
			})
		})
	}
}
