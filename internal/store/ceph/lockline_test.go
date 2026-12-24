package ceph

import (
	"bytes"
	"context"
	"errors"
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
				if line.head != nil || len(line.waiting) != 0 {
					t.Error("the line is not empty after everyone left it")
				}
			})
		})
	}
}

// ONE THAT GIVES UP LEAVES THE LINE, whether it was waiting or had just been called, and
// one that finds the lock held elsewhere lets a clone go before it.
func TestATurnGivenUpOrCededHoldsNobodyUp(t *testing.T) {
	t.Parallel()

	var line lockLine
	head := line.enter("head", lockForUpkeep)
	gone := line.enter("gone", lockForClone)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := line.wait(ctx, gone, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait = %v, want the cancellation", err)
	}
	line.leave(gone)

	clone := line.enter("clone", lockForClone)
	if !line.jobWaits() {
		t.Error("a waiting clone is not said to wait")
	}
	line.cede(head)
	if line.head != clone {
		t.Fatalf("the head after a cede is %q, want the clone", line.head.op)
	}
	if line.jobWaits() {
		t.Error("upkeep waiting alone is said to be a job")
	}
	// CALLED AND THEN GIVEN UP: its place passes on.
	line.leave(clone)
	if line.head != head {
		t.Fatal("the ceded turn did not come back to the head")
	}
	line.leave(head)
	if line.head != nil {
		t.Error("the line has a head after everyone left it")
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
		c.log = slog.New(slog.NewTextHandler(&lockedWriter{mu: &mu, w: &out}, nil))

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
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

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
			seen[c.lockLine.head.op] = c.lockLine.head.class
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
	for op, want := range map[string]lockClass{
		"a clone": lockForClone, "a discard": lockForJob,
		"setting quota marks": lockForUpkeep, evictExpired.String(): lockForUpkeep,
	} {
		if got, ok := seen[op]; !ok || got != want {
			t.Errorf("%s asked in class %d (%v), want %d; saw %v", op, got, ok, want, seen)
		}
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
