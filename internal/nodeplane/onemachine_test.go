package nodeplane

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// deadConn is an answer's connection that went before the answer did.
type deadConn struct{ header http.Header }

func (d *deadConn) Header() http.Header       { return d.header }
func (d *deadConn) WriteHeader(int)           {}
func (d *deadConn) Write([]byte) (int, error) { return 0, errors.New("the connection is gone") }

// ONE MACHINE A LEASE (#2655), the control plane's half: a launch is handed out once, whatever happens
// between the control plane and the node afterwards. Sending one again would have to be the same launch,
// answered with what the first did, never a second machine.
func TestALaunchIsHandedOutOnceWhateverHappensNext(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// taken is whether a node took the launch, by a poll whose answer it never got.
		taken bool
		// then is what happens next, answering the plane that serves and the process that polls it.
		then func(t *testing.T, p *Plane) (*Plane, string)
	}{
		{name: "the connection is lost", taken: true, then: func(_ *testing.T, p *Plane) (*Plane, string) {
			return p, "first"
		}},
		{name: "the same process registers again", taken: true, then: func(t *testing.T, p *Plane) (*Plane, string) {
			t.Helper()
			registerIncarnation(t, p, "n1", "first")

			return p, "first"
		}},
		{name: "another process replaces it, as an upgrade does", taken: true,
			then: func(t *testing.T, p *Plane) (*Plane, string) {
				t.Helper()
				registerIncarnation(t, p, "n1", "second")

				return p, "second"
			}},
		{name: "the control plane is restarted", taken: true, then: func(t *testing.T, _ *Plane) (*Plane, string) {
			t.Helper()
			next := testPlane(t, WithCommandTimeout(time.Hour))
			next.SetPollWindowForTest(50 * time.Millisecond)
			registerIncarnation(t, next, "n1", "first")

			return next, "first"
		}},
		{name: "the node leaves before it took it, and comes back", then: func(t *testing.T, p *Plane) (*Plane, string) {
			t.Helper()
			if err := p.Withdraw(t.Context(), "n1", "first"); err != nil {
				t.Fatalf("withdraw: %v", err)
			}
			registerIncarnation(t, p, "n1", "second")

			return p, "second"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			p := testPlane(t, WithCommandTimeout(time.Hour))
			p.SetPollWindowForTest(50 * time.Millisecond)
			registerIncarnation(t, p, "n1", "first")

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			launched := make(chan error, 1)
			go func() { launched <- p.NewRunner().Launch(ctx, testLease(), dispatch.Job{RequestID: 7}) }()

			waitForQueued(t, p, "n1")

			if tc.taken {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/nodes/n1/poll",
					strings.NewReader("{}"))
				req.Header.Set(nodeapi.HeaderIncarnation, "first")
				Handler(slog.New(slog.DiscardHandler), p, nil, nil).
					ServeHTTP(&deadConn{header: http.Header{}}, req)

				if n := p.QueuedForTest("n1"); n != 0 {
					t.Fatalf("the poll left %d commands queued, so it took no launch", n)
				}
			}

			serving, incarnation := tc.then(t, p)

			for range 3 {
				if cmd, ok, err := serving.Poll(t.Context(), "n1", incarnation); err != nil || ok {
					t.Fatalf("a poll was given %+v (ok %v, err %v), want nothing", cmd, ok, err)
				}
			}

			cancel()

			// WHAT ITS CALLER IS TOLD IS WHAT KEEPS IT FROM ASKING AGAIN for a lease that may have a machine.
			select {
			case err := <-launched:
				if errors.Is(err, dispatch.ErrCustody) != tc.taken || err == nil {
					t.Errorf("its caller was told %v; custody wanted: %v", err, tc.taken)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the launch's caller is still waiting")
			}

			if cmd, ok, err := serving.Poll(t.Context(), "n1", incarnation); err != nil || ok {
				t.Errorf("after its caller was told, a poll was given %+v (ok %v, err %v)", cmd, ok, err)
			}
		})
	}
}
