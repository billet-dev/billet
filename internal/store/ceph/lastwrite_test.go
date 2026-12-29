package ceph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// takingTime has every command of f take its time first, and calls killed with a write ended before
// it had answered.
func takingTime(f *cacheFake, takes time.Duration, killed func(string)) runner {
	return func(ctx context.Context, bin string, args []string) ([]byte, error) {
		// rbd is never started for a caller done already.
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrNotStarted, err)
		}

		select {
		case <-time.After(takes):
			return f.run(ctx, bin, args)
		case <-ctx.Done():
			if slices.Contains(args, "image-meta") && (slices.Contains(args, "set") || slices.Contains(args, "remove")) ||
				slices.Contains(args, "lock") && (slices.Contains(args, "add") || slices.Contains(args, "rm")) {
				killed(strings.Join(args, " "))
			}

			return nil, ctx.Err()
		}
	}
}

// NO WRITE TO THE INDEX IS KILLED WHENEVER ITS CALLER STOPS, whether its time ran out or it was
// cancelled: a killed one has every later writer wait 5 s a command (rbdWrite).
func TestNoWriteIsKilledWithItsCaller(t *testing.T) {
	t.Parallel()

	for name, ends := range map[string]func(context.Context, time.Duration) (context.Context, context.CancelFunc){
		"its time ran out": context.WithTimeout,
		"it was cancelled": func(ctx context.Context, after time.Duration) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			timer := time.AfterFunc(after, cancel)

			return ctx, func() { timer.Stop(); cancel() }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const command = 40 * time.Millisecond

				finished, stopped := 0, 0
				for after := command / 4; after < 12*command; after += command / 2 {
					f := newCacheFake()
					c := cacheClient(t, f)
					c.run = takingTime(f, command, func(write string) { t.Errorf("stopped after %s, it killed %q", after, write) })

					ctx, end := ends(t.Context(), after)
					err := c.withCacheLock(upkeepFor(ctx, "a test"), time.Now(), func(time.Time) error {
						if err := ctx.Err(); err != nil {
							t.Errorf("stopped after %s, its work began after its end: %v", after, err)
						}
						if err := c.metaSet(ctx, c.cacheIndex(), "k", "v"); err != nil {
							return err
						}

						return c.metaRemove(ctx, c.cacheIndex(), "k")
					})
					end()
					if f.lockCookie != "" {
						t.Errorf("stopped after %s, it left the lock held (%v)", after, err)
					}
					if err == nil {
						finished++
					} else {
						stopped++
					}
				}
				if finished == 0 || stopped == 0 {
					t.Errorf("%d finished and %d stopped, want some of each", finished, stopped)
				}
			})
		})
	}
}

// A STOP WAITS cancelledWriteGrace FOR A WRITE THAT DOES NOT ANSWER, also one whose caller's time had
// run out before it, which has a write's own bound while nothing stops.
func TestAWriteThatDoesNotAnswerEnds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newCacheFake()
		c := cacheClient(t, f)
		c.run = takingTime(f, time.Hour, func(string) {})

		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, cancel)
		began := time.Now()
		err := c.metaSet(ctx, c.cacheIndex(), "k", "v")
		if took := time.Since(began); !errors.Is(err, context.Canceled) || took != time.Second+cancelledWriteGrace {
			t.Errorf("a cancelled write ended after %s with %v, want %s past its stop", took, err, cancelledWriteGrace)
		}

		ctx, cancel = context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		began = time.Now()
		err = c.metaSet(ctx, c.cacheIndex(), "k", "v")
		if took := time.Since(began); !errors.Is(err, context.DeadlineExceeded) || took != c.wait {
			t.Errorf("a write out of time ended after %s with %v, want %s", took, err, c.wait)
		}

		stop := make(chan struct{})
		c = cacheClient(t, f)
		c.run = takingTime(f, time.Hour, func(string) {})
		WithStop(stop)(c)
		time.AfterFunc(3*time.Second, func() { close(stop) })
		ctx, cancel = context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		began = time.Now()
		err = c.metaSet(ctx, c.cacheIndex(), "k", "v")
		if took := time.Since(began); err == nil || took != 3*time.Second+cancelledWriteGrace {
			t.Errorf("a write out of time ended after %s with %v, want %s past the stop", took, err, cancelledWriteGrace)
		}
	})
}

// A PASS WHOSE TIME IS NEARLY UP BEGINS NO OTHER KEY AND NO OTHER REMOVAL, and one with time does.
func TestAPassNearlyOverBeginsNoWrite(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		left time.Duration
		want bool
	}{
		"nearly over": {left: lastWriteMargin - time.Second},
		"with time":   {left: lastWriteMargin + time.Minute, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				const key = "acme/api/sticky-ref/7/npm"

				f := newCacheFake()
				c := cacheClient(t, f)
				idle := time.Now().UTC().Add(-2 * time.Hour)
				quotaGeneration(t, f, c, key, idle, 1)

				ctx, end := context.WithTimeout(t.Context(), tc.left)
				defer end()
				_, err := c.SetQuotaMarks(ctx, []string{"acme/api/"}, []QuotaMark{{Key: key, LastUsed: idle}})
				if marked := quotaMarked(t, f, c, pointerKey(key)); marked != tc.want {
					t.Errorf("the key was marked: %t, want %t", marked, tc.want)
				}
				if tc.want && err != nil || !tc.want && !errors.Is(err, ErrQuotaMarkBudget) {
					t.Errorf("SetQuotaMarks = %v", err)
				}
			})
			synctest.Test(t, func(t *testing.T) {
				f, clients, taken := siteOf(t, 1, 3, 100*time.Millisecond, time.Millisecond)

				ctx, end := context.WithTimeout(t.Context(), tc.left)
				defer end()
				err := clients[0].EvictSuperseded(ctx)
				if spent, stopped := errors.AsType[budgetSpentError](err); stopped == tc.want || stopped && spent == "" || ctx.Err() != nil {
					t.Errorf("the sweep answered %v, stopped for its time: %t (%v)", err, stopped, ctx.Err())
				}
				if took := taken(0) > 0; took != tc.want {
					t.Errorf("the sweep removed something: %t, want %t (%v, %d calls)", took, tc.want, err, len(f.calls))
				}
			})
		})
	}
}

// A SWEEP STOPPED BY ITS TIME IS GONE ON WITH where it stopped, and says so as one out of budget does.
func TestASweepStoppedByItsTimeIsGoneOnWith(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f, clients, taken := siteOf(t, 1, 60, time.Second, time.Millisecond)

		ctx, end := context.WithTimeout(t.Context(), lastWriteMargin+10*time.Second)
		defer end()
		err := clients[0].EvictSuperseded(ctx)
		if spent, stopped := errors.AsType[budgetSpentError](err); !stopped || spent == "" || ctx.Err() != nil {
			t.Errorf("the sweep answered %v (%v), want one stopped with its time not up", err, ctx.Err())
		}
		if n := taken(0); n == 0 || n == 60 {
			t.Errorf("the sweep removed %d of 60, want some", n)
		}
		last := ""
		for _, call := range f.calls {
			if i := slices.IndexFunc(call, func(arg string) bool { return strings.HasPrefix(arg, "billet-cache/cache-g-") }); i >= 0 && removesGeneration(call) {
				last = strings.TrimPrefix(call[i], "billet-cache/")
			}
		}
		if at := clients[0].evictionCursor(evictSuperseded); *at != last || last == "" {
			t.Errorf("the next sweep goes on after %q, want the last one judged, %q", *at, last)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		_, clients, _ := siteOf(t, 1, 5, 20*time.Second, time.Millisecond)

		ctx, end := context.WithTimeout(t.Context(), lastWriteMargin+10*time.Second)
		defer end()
		err := clients[0].EvictSuperseded(ctx)
		if !errors.Is(err, context.DeadlineExceeded) || *clients[0].evictionCursor(evictSuperseded) == "" {
			t.Errorf("a sweep whose time ran out in a removal answered %v and goes on after %q",
				err, *clients[0].evictionCursor(evictSuperseded))
		}
	})
}

// A GOLDEN'S LOCK ANSWERED TOO LATE IS GIVEN BACK AS ITS HOLDER WOULD, asked again where a release
// failed: one left behind holds every other node up until its stale bound.
func TestAGoldenLockAnsweredLateIsGivenBack(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newCacheFake()
		f.lockRemoveErrOn, f.lockRemoveErr = 1, errors.New("no answer")
		c := cacheClient(t, f)
		c.run = takingTime(f, 40*time.Millisecond, func(write string) { t.Errorf("it killed %q", write) })
		c.lockImages.Store(c.cfg.CachePool+"/"+goldenShareLockName, struct{}{})

		ctx, end := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer end()
		lock, err := c.takeShareLock(ctx)
		if lock != nil || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errLockUndecided) {
			t.Errorf("takeShareLock = %v, %v, want its time's end", lock, err)
		}
		if f.lockAdds != 1 || f.lockRemoves != 2 || f.lockCookie != "" {
			t.Errorf("%d requests and %d releases left the lock held by %q, want 1, 2 and nobody",
				f.lockAdds, f.lockRemoves, f.lockCookie)
		}
	})
}

// A LOCK REQUEST NEVER SENT IS NEVER IN DOUBT: nothing is asked of the store about it.
func TestALockRequestNeverSentIsNotInDoubt(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	c.run = takingTime(f, 0, func(string) {})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := c.takeLock(ctx, c.cacheIndex(), "billet-import-host-1-aaaaaaaaaaaaaaaa-1", time.Now(), CacheLockStaleAfter)
	if !errors.Is(err, ErrNotStarted) || !errors.Is(err, context.Canceled) || errors.Is(err, errLockUndecided) {
		t.Errorf("takeLock = %v, want one never started", err)
	}
	if f.ranWith("lock", "ls") {
		t.Error("it asked who holds a lock it never asked for")
	}
}
