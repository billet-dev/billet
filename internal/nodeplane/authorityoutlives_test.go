package nodeplane

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
)

// A READ OF GITHUB OUTLIVES THE NODE'S ASK THAT STARTED IT, so the node's next
// ask finds its decided answer (#1676). The node gives up on an ask after two
// seconds; a read cancelled with that request was kept as undecided for thirty,
// the next ask was told unproven, and its restore went to GitHub, which had
// never seen a key only the site's store held. Each read here, like the real
// ones, decides only on a context still live when it is answered.
func TestAReadOutlivesTheAskThatStartedIt(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)
	decided := dispatch.CacheAuthority{LeaseID: "l1", JobID: "job-1", RunID: 31, Proven: true}
	early := dispatch.CacheAuthority{LeaseID: "l1", JobID: "job-1", RunID: 31, Proven: true, Provisional: true}

	t.Run("a bound job's read", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			var memory authorityMemory
			binding := alloc.PoolRunner{JobID: "job-1", RunID: 31}
			now := time.Now()
			reads := 0

			request, giveUp := context.WithCancel(t.Context())
			read := func(ctx context.Context) (dispatch.CacheAuthority, answerStanding) {
				reads++
				giveUp()
				if ctx.Err() != nil {
					return dispatch.CacheAuthority{LeaseID: "l1", JobID: "job-1", RunID: 31}, answerUndecided
				}

				return decided, answerDecided
			}
			memory.resolve(request, "l1", binding, now, read, log)
			synctest.Wait()

			if got, _ := memory.resolve(t.Context(), "l1", binding, now.Add(time.Second), read, log); got != decided ||
				reads != 1 {
				t.Errorf("the next ask was answered %+v after %d reads, want the decided %+v after one", got,
					reads, decided)
			}
		})
	})

	t.Run("an unbound job's early read", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			var memory earlyAuthorities
			now := time.Now()
			reads := 0

			request, giveUp := context.WithCancel(t.Context())
			read := func(ctx context.Context) (dispatch.CacheAuthority, error) {
				reads++
				giveUp()
				if err := ctx.Err(); err != nil {
					return dispatch.CacheAuthority{}, err
				}

				return early, nil
			}
			memory.resolve(request, "l1", 31, now, false, read, log)
			synctest.Wait()

			if got := memory.resolve(t.Context(), "l1", 31, now.Add(time.Second), false, read, log); got != early ||
				reads != 1 {
				t.Errorf("the next ask was answered %+v after %d reads, want the early %+v after one", got, reads,
					early)
			}
		})
	})
}

// A CALLER IS NOT HELD PAST ITS OWN REQUEST WHILE A READ RUNS THROUGH: the one
// that started the read and one waiting on it each return when their request
// ends, so a node that gave up does not pin its connection to the wire for the
// read's ten seconds; the read's answer is still what the next ask finds.
func TestACallerIsNotHeldPastItsRequest(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)
	decided := dispatch.CacheAuthority{LeaseID: "l1", JobID: "job-1", RunID: 31, Proven: true}

	t.Run("a bound job's read", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			var memory authorityMemory
			binding := alloc.PoolRunner{JobID: "job-1", RunID: 31}
			now := time.Now()
			release := make(chan struct{})
			read := func(context.Context) (dispatch.CacheAuthority, answerStanding) {
				<-release

				return decided, answerDecided
			}

			// THE STARTER AND A WAITER, each giving up after two seconds.
			returned := make(chan time.Duration, 2)
			for range 2 {
				go func() {
					ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
					defer cancel()
					start := time.Now()
					memory.resolve(ctx, "l1", binding, now, read, log)
					returned <- time.Since(start)
				}()
			}

			for range 2 {
				if waited := <-returned; waited != 2*time.Second {
					t.Errorf("a caller returned after %v, want when its request ended, 2s", waited)
				}
			}

			close(release)
			synctest.Wait()
			if got, _ := memory.resolve(t.Context(), "l1", binding, now.Add(time.Second), read, log); got != decided {
				t.Errorf("the next ask was answered %+v, want the read's %+v", got, decided)
			}
		})
	})

	t.Run("an unbound job's early read", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			var memory earlyAuthorities
			now := time.Now()
			early := dispatch.CacheAuthority{LeaseID: "l1", JobID: "job-1", RunID: 31, Proven: true,
				Provisional: true}
			release := make(chan struct{})
			read := func(context.Context) (dispatch.CacheAuthority, error) {
				<-release

				return early, nil
			}

			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			start := time.Now()
			memory.resolve(ctx, "l1", 31, now, false, read, log)
			if waited := time.Since(start); waited != 2*time.Second {
				t.Errorf("the caller returned after %v, want when its request ended, 2s", waited)
			}

			close(release)
			synctest.Wait()
			if got := memory.resolve(t.Context(), "l1", 31, now.Add(time.Second), false, read, log); got != early {
				t.Errorf("the next ask was answered %+v, want the read's %+v", got, early)
			}
		})
	})
}

// AN EARLY READ'S NEXT IS DUE earlyRetryAfter AFTER IT ENDED, not after the ask
// that started it: a read that ran ten seconds and failed is not read again by
// an ask that comes four seconds after the first, which a spacing counted from
// the ask would have let through at once.
func TestAnEarlyReadsNextIsDueAfterItEnded(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var memory earlyAuthorities
		log := slog.New(slog.DiscardHandler)
		now := time.Now()
		reads := 0
		slow := func(context.Context) (dispatch.CacheAuthority, error) {
			reads++
			time.Sleep(10 * time.Second)

			return dispatch.CacheAuthority{}, context.DeadlineExceeded
		}

		memory.resolve(t.Context(), "l1", 31, now, false, slow, log)
		memory.resolve(t.Context(), "l1", 31, now.Add(10*time.Second+earlyRetryAfter-time.Second), false, slow, log)
		if reads != 1 {
			t.Fatalf("an ask %v after the first, inside earlyRetryAfter of the read's end, read %d times, want once",
				10*time.Second+earlyRetryAfter-time.Second, reads)
		}

		memory.resolve(t.Context(), "l1", 31, now.Add(10*time.Second+earlyRetryAfter), false, slow, log)
		if reads != 2 {
			t.Errorf("an ask earlyRetryAfter after the read's end read %d times in all, want twice", reads)
		}
	})
}
