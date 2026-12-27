package nodeplane_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// slowStore is a ledger that ran out of time while it read a runner's row.
type slowStore struct {
	*fakeStore

	err error
}

func (s *slowStore) PoolRunnerByLease(context.Context, string) (alloc.PoolRunner, error) {
	return alloc.PoolRunner{}, s.err
}

func (s *slowStore) PoolRunnerByName(context.Context, string) (alloc.PoolRunner, error) {
	return alloc.PoolRunner{}, s.err
}

// A WITHDRAWAL THAT RAN OUT OF TIME ON THE CONTROL PLANE IS NOT ONE THAT HAPPENED: the node destroys a
// machine on a withdrawal, and GitHub's refusal to remove a runner at work is what keeps one whose
// launch only seemed to fail. Asked over the real wire, by both of the node's withdrawals, and as a
// node of an earlier release reads the answer, which takes any status under 300 for done.
func TestAWithdrawalThatRanOutOfTimeIsNotDone(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		ledger, github, guard error
		done                  bool
	}{
		"GitHub's call ran out of time":   {github: fmt.Errorf("remove the runner: %w", context.DeadlineExceeded)},
		"GitHub's call was cancelled":     {github: fmt.Errorf("remove the runner: %w", context.Canceled)},
		"the ledger's read ran out":       {ledger: fmt.Errorf("read the runner: %w", context.DeadlineExceeded)},
		"the ledger's read was cancelled": {ledger: fmt.Errorf("read the runner: %w", context.Canceled)},
		"the check of who holds the lease ran out": {
			guard: fmt.Errorf("read the lease: %w", context.DeadlineExceeded)},
		"GitHub refused":           {github: errors.New("the runner is running a job")},
		"GitHub removed it":        {done: true},
		"its registration is gone": {ledger: alloc.ErrLeaseNotFound, done: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			base := &fakeStore{
				leaseErr: tc.guard,
				lease:    &alloc.Lease{ID: "l1", Tier: "billet-2vcpu", Node: "n1", Epoch: 1, RequestID: 7},
				launched: map[string]bool{"l1": true},
				pool: map[string]alloc.PoolRunner{"billet-l1": {LeaseID: "l1", Tier: "billet-2vcpu",
					LaunchRequestID: 7, RunnerID: 91, RunnerName: "billet-l1", Status: alloc.PoolRunnerIdle}},
			}

			// THE CHECK ASKS THE LEDGER only about a lease this process has not been seen to hold.
			if tc.guard != nil {
				base.launched = nil
			}

			var store nodeplane.LeaseStore = base
			if tc.ledger != nil {
				store = &slowStore{fakeStore: base, err: tc.ledger}
			}

			quiet := slog.New(slog.DiscardHandler)
			p := nodeplane.New(quiet, deployment, time.Minute)
			srv := servedOnce(t, nodeplane.Handler(quiet, p, store, &returnedJIT{removeErr: tc.github}))

			client := dial(t, srv.URL)

			// ONE GONE ALREADY IS DONE only where the node names no runner: a name nobody holds is refused.
			named := tc.done && tc.ledger == nil
			if err := client.RemoveRunner(t.Context(), "l1", 91, "billet-l1"); (err == nil) != named {
				t.Errorf("RemoveRunner = %v, want done %t", err, named)
			}

			if err := client.EnsureRunnerRemoved(t.Context(), "l1"); (err == nil) != tc.done {
				t.Errorf("EnsureRunnerRemoved = %v, want done %t", err, tc.done)
			}

			if status := removeAsAnEarlierNode(t, client, srv); (status < 300) != tc.done {
				t.Errorf("an earlier node is answered %d, which it reads as done %t, want %t", status,
					status < 300, tc.done)
			}

			if marked := len(base.deregistered) > 0; marked != (tc.done && tc.ledger == nil) {
				t.Errorf("the lease is marked deregistered: %t", marked)
			}
		})
	}
}

// servedOnce serves h, and fails the test when a request was answered twice, which net/http only logs.
func servedOnce(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()

	srv := httptest.NewUnstartedServer(h)
	srv.Config.ErrorLog = log.New(answeredTwice{t}, "", 0)
	srv.Start()
	t.Cleanup(srv.Close)

	return srv
}

type answeredTwice struct{ t *testing.T }

func (a answeredTwice) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("superfluous")) {
		a.t.Errorf("a request was answered twice: %s", b)
	}

	return len(b), nil
}

// removeAsAnEarlierNode asks for the lease's withdrawal by hand and answers the bare status, which is
// all a node of an earlier release looked at.
func removeAsAnEarlierNode(t *testing.T, client *nodeclient.Client, srv *httptest.Server) int {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		srv.URL+"/v1/nodes/n1/leases/l1/runner/remove", bytes.NewReader([]byte("{}")))
	if err != nil {
		t.Fatalf("build the request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(nodeapi.HeaderIncarnation, client.Incarnation())

	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Errorf("close the answer: %v", err)
	}

	return resp.StatusCode
}
