package scaleset

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/fakeactions"
	"github.com/billet-dev/billet/internal/server"
)

// A POLL A STOP CANCELLED SAYS WHETHER GITHUB COULD STILL HOLD IT: it is dated while its first request
// is out, whichever credential the client was built with, and not once the client has retried it.
func TestACancelledPollIsDatedUnlessItWasRetried(t *testing.T) {
	t.Parallel()

	appKey := func(t *testing.T, f *fakeActions) Config {
		t.Helper()

		return f.config(t)
	}
	source := func(t *testing.T, f *fakeActions) Config {
		t.Helper()

		return tokenConfig(t, f, newStubTokens("minted"))
	}

	for name, c := range map[string]struct {
		config func(*testing.T, *fakeActions) Config
		// first is GitHub's answer to the first request, or 0 where that is the one it holds.
		first int
		// waits is that the first answer has the client wait before it retries, and be stopped then.
		waits bool
		dated bool
		// drops is that the first two requests' connections are lost with no answer.
		drops bool
	}{
		// TWO, since net/http itself may send the first again on a new connection.
		"lost, then retried":                {config: appKey, drops: true},
		"held, with an App key":             {config: appKey, dated: true},
		"held, with a token source":         {config: source, dated: true},
		"retried, with an App key":          {config: appKey, first: http.StatusBadGateway},
		"retried, with a token source":      {config: source, first: http.StatusBadGateway},
		"refused, and waiting to retry":     {config: appKey, first: http.StatusServiceUnavailable, waits: true},
		"told to slow down, and waiting to": {config: appKey, first: http.StatusTooManyRequests, waits: true},
		// The vendored client has the shared one retry this too, once it has renewed its credentials.
		"refused, then retried": {config: appKey, first: http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				polls atomic.Int32
				f     *fakeActions
			)

			held := make(chan struct{})
			f = newFakeActions(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.Contains(r.URL.Path, "/sessions"):
					writeJSON(t, w, fakeactions.SessionJSON("3f8a1c22-0000-4000-8000-000000000001", "billet",
						scaleSetJSON(7, testSetName), f.URL+"/queue", "queue-token"))
				case strings.HasPrefix(r.URL.Path, "/queue"):
					switch n := polls.Add(1); {
					case n <= 2:
						// TWO POLLS ANSWERED FIRST, whose dates the next must not keep.
						w.WriteHeader(http.StatusAccepted)
					case c.drops && n <= 4:
						panic(http.ErrAbortHandler)
					case n == 3 && c.first != 0:
						if c.waits {
							w.Header().Set("Retry-After", "3600")
							defer close(held)
						}
						w.WriteHeader(c.first)
					default:
						close(held)
						<-r.Context().Done()
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})

			client, err := New(c.config(t, f), nil)
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			session, err := client.Session(t.Context(), 7, "billet")
			if err != nil {
				t.Fatalf("Session: %v", err)
			}

			holder, ok := session.(server.PollHolder)
			if !ok {
				t.Fatal("the session does not say when its poll was sent")
			}

			if _, err := session.GetMessage(t.Context(), 0, 0); !errors.Is(err, server.ErrNoMessage) {
				t.Fatalf("GetMessage: %v", err)
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			go func() {
				select {
				case <-held:
				case <-ctx.Done():
					return
				case <-time.After(time.Minute):
					t.Error("the poll to hold never reached GitHub")
				}
				// THE REFUSAL HAS TO REACH THE CLIENT FIRST, or the stop finds the request still out.
				for until := time.Now().Add(time.Minute); c.waits && !holder.PollHeldSince().IsZero(); {
					if time.Now().After(until) {
						t.Error("the refusal never undated the poll")

						break
					}
					time.Sleep(time.Millisecond)
				}
				cancel()
			}()

			// ONE CALLED ONCE ITS CONTEXT IS OVER was never sent, so nobody holds it.
			over, end := context.WithCancel(t.Context())
			end()

			if _, err := session.GetMessage(over, 0, 0); !errors.Is(err, context.Canceled) {
				t.Fatalf("a poll under a cancelled context answered %v", err)
			}
			if since := holder.PollHeldSince(); !since.IsZero() {
				t.Fatalf("a poll that was never sent is said to be held since %v", since)
			}

			if _, err := session.GetMessage(t.Context(), 0, 0); !errors.Is(err, server.ErrNoMessage) {
				t.Fatalf("GetMessage: %v", err)
			}

			called := time.Now()

			// THE LISTENER KNOWS A STOP BY THIS ERROR, through every layer of the client's.
			if _, err := session.GetMessage(ctx, 0, 0); !errors.Is(err, context.Canceled) {
				t.Fatalf("a cancelled poll answered %v, want its cancellation", err)
			}

			since := holder.PollHeldSince()
			if since.IsZero() == c.dated {
				t.Errorf("GitHub is said to hold the poll since %v, want a time %t", since, c.dated)
			}
			if c.dated && (since.Before(called) || since.After(time.Now())) {
				t.Errorf("dated %s after the poll was called, want a time within it", since.Sub(called))
			}
		})
	}
}

// WHAT RENEWS THE CLIENT'S CREDENTIALS IS NO POLL, though it goes under the poll's context.
func TestOnlyThePollItselfIsDated(t *testing.T) {
	t.Parallel()

	for method, dated := range map[string]bool{http.MethodGet: true, http.MethodPost: false, http.MethodPatch: false} {
		var held pollHeld

		ctx := context.WithValue(t.Context(), pollHeldKey{}, &held)
		req, err := http.NewRequestWithContext(ctx, method, "https://github.invalid/", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}

		datePolls(nil)(nil, req, 0)

		if (held.Load() != nil) != dated {
			t.Errorf("a %s is dated %v, want %t", method, held.Load(), dated)
		}

		before := time.Now().Add(-time.Second)
		held.Store(&before)
		datePolls(nil)(nil, req, 0)

		if (held.Load() == &before) == dated {
			t.Errorf("a %s after a poll leaves %v, want the poll's date replaced: %t", method, held.Load(), dated)
		}
	}
}
