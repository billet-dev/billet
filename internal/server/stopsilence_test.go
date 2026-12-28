package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// A STOP DURING AN OUTAGE IS A LONG GAP, however soon the next start: its poll was in the client's
// retries, so GitHub had heard nothing since its last answer, though the close went through. One in a
// quiet poll is a short gap, and neither is told apart by anything but the client's own word.
func TestAStopInTheMiddleOfAnOutageIsALongGap(t *testing.T) {
	t.Parallel()

	for name, retried := range map[string]bool{"the client was retrying": true, "a quiet poll": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				w := newGapWorld(t)
				w.closedAgo(time.Second, time.Second)

				var lost atomic.Bool
				opened := w.newSession
				w.newSession = func(label string) Session {
					session, ok := opened(label).(*fakeSession)
					if !ok {
						t.Error("not a fake session")
					}
					session.onPollCtx = func(ctx context.Context) error {
						if !lost.Load() {
							return nil
						}
						if retried {
							session.heldSince = time.Time{}
						}
						<-ctx.Done()

						return ctx.Err()
					}

					return session
				}

				stop := w.run(t)
				passes(10*time.Minute + 20*time.Second)
				if got := w.starts(); len(got) != 0 {
					t.Fatalf("started %v before the stop", got)
				}

				// Each tier's poll in hand is answered 30 s from now, and the next is lost for 50.
				lost.Store(true)
				passes(80 * time.Second)
				stop()
				lost.Store(false)

				if len(w.saved) != 1 || len(w.saved[0]) != 2 {
					t.Fatalf("recorded %v, want both tiers once", w.saved)
				}
				for _, c := range w.saved[0] {
					want := time.Duration(0)
					if retried {
						want = 50 * time.Second
					}
					// ROUNDED: on a Mac SQLite waits for a lock with time.Sleep, a microsecond at a
					// time, and inside the bubble that moves the clock.
					if got := time.Since(c.ClosedAt).Round(time.Millisecond); got != want || c.Owed {
						t.Errorf("recorded %+v, closed %s ago; want %s and nothing owed", c, got, want)
					}
				}

				time.Sleep(time.Second)
				w.run(t)
				passes(10 * time.Minute)

				if got := w.starts(); (len(got) == 1) != retried || len(got) > 1 {
					t.Errorf("the next start started %v, want a runner %t", got, retried)
				}
			})
		})
	}
}

// UNTIL WHEN GITHUB IS TAKEN TO HAVE HAD A POLL, by how the last one ended.
func TestHowLongAStopTakesGitHubToHaveBeenPolled(t *testing.T) {
	t.Parallel()

	stopped := fmt.Errorf("get message: %w", context.Canceled)

	for name, c := range map[string]struct {
		// sent is when the poll's one request was, after the last answer, and ended when it was over.
		sent, ended time.Duration
		retried     bool
		err         error
		want        time.Duration
	}{
		"answered with nothing":           {ended: 50 * time.Second, err: ErrNoMessage, want: 50 * time.Second},
		"answered, whatever was retried":  {ended: 3 * time.Minute, retried: true, want: 3 * time.Minute},
		"stopped in its first request":    {sent: time.Second, ended: 20 * time.Second, err: stopped, want: 20 * time.Second},
		"out for as long as GitHub holds": {ended: gapPollHeld, err: stopped, want: gapPollHeld},
		"out for longer":                  {ended: gapPollHeld + time.Nanosecond, err: stopped},
		"stopped in a retry":              {ended: 20 * time.Second, retried: true, err: stopped},
		"failed":                          {ended: 20 * time.Second, err: errors.New("github: 502")},
		"sent just short of a gap":        {sent: sessionGapProved - 1, ended: time.Minute, err: stopped, want: gapPollHeld},
		"sent late, stopped soon":         {sent: 40 * time.Second, ended: 50 * time.Second, err: stopped, want: 50 * time.Second},
		"sent after a gap":                {sent: sessionGapProved, ended: time.Minute, err: stopped},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				var got ClosedSession

				at := time.Now()
				l := &Listener{tier: "a", scaleSetID: 1, gapClosed: func(c ClosedSession) { got = c },
					gap: newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a")}, nil)}
				l.noteOpened()

				session := &fakeSession{heldSince: at.Add(c.sent)}
				if c.retried {
					session.heldSince = time.Time{}
				}
				l.notePolled(session, at.Add(c.ended), c.err)

				// FIVE MINUTES OF TEARDOWN, or of a message being handled, is no poll.
				time.Sleep(5 * time.Minute)
				l.noteClosed(handoffSessionClosed)

				if !got.ClosedAt.Equal(at.Add(c.want)) {
					t.Errorf("dated %s after the last answer, want %s", got.ClosedAt.Sub(at), c.want)
				}
			})
		})
	}
}

// A POLL ENDS WHERE IT RETURNED, not when the loop came to its answer, which may be a launch later.
func TestAPollIsHeldUntilItReturned(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		at := time.Now()
		l := NewListener(nil, "a", &fakeSession{longPoll: 20 * time.Second}, WithBackgroundLaunches())
		l.afterPollDated = func() { time.Sleep(time.Minute) }

		if answer := l.exchange(t.Context(), 1, false); !errors.Is(answer.err, ErrNoMessage) {
			t.Fatalf("the poll answered %v", answer.err)
		}

		if got := l.polled.until.Sub(at); got != 20*time.Second {
			t.Errorf("held until %s after it was sent, want 20s", got)
		}
	})
}
