package ceph

import (
	"context"
	"errors"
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
			return nil, err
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
						if err := c.metaSet(ctx, c.cacheIndex(), "k", "v"); err != nil {
							return err
						}

						return c.metaRemove(ctx, c.cacheIndex(), "k")
					})
					end()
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

// A STOP WAITS cancelledWriteGrace FOR A WRITE THAT DOES NOT ANSWER, and one whose caller's time ran
// out has a write's own bound.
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
				if took := taken(0) > 0; took != tc.want {
					t.Errorf("the sweep removed something: %t, want %t (%v, %d calls)", took, tc.want, err, len(f.calls))
				}
			})
		})
	}
}
