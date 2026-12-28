package nodeplane_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// A CHANGE THE LEDGER RAN OUT OF TIME ON IS ANSWERED AN ERROR (#2688), which a node of an earlier
// release, taking any status under 300 for done, reads as not done too.
func TestAChangeThatRanOutOfTimeIsAnsweredAnError(t *testing.T) {
	t.Parallel()

	for ending, cause := range map[string]error{
		"ran out of time": context.DeadlineExceeded, "was cancelled": context.Canceled,
	} {
		failed := fmt.Errorf("write the ledger: %w", cause)

		for route, tc := range map[string]struct {
			set  func(*fakeStore)
			body any
		}{
			"bind":      {func(s *fakeStore) { s.bindErr = failed }, nodeapi.BindRequest{Epoch: 1, Node: "n1"}},
			"heartbeat": {func(s *fakeStore) { s.heartbeatErr = failed }, nodeapi.HeartbeatRequest{Epoch: 1}},
			"failure": {func(s *fakeStore) { s.failureErr = failed },
				nodeapi.MarkFailureRequest{Epoch: 1, Reason: alloc.LaunchFailedReason}},
			"resize": {func(s *fakeStore) { s.resizeErr = failed },
				nodeapi.ResizeRequest{Epoch: 1, InstanceType: "m7i.xlarge", VCPU: 4, Memory: 16 * config.GiB}},
			"release": {func(s *fakeStore) { s.releaseErr = failed },
				nodeapi.ReleaseRequest{Epoch: 1, Outcome: string(alloc.PhaseDone)}},
		} {
			t.Run(route+" "+ending, func(t *testing.T) {
				t.Parallel()

				store := &fakeStore{
					lease:    &alloc.Lease{ID: "l1", Tier: "billet-2vcpu", Node: "n1", Epoch: 1, RequestID: 7},
					launched: map[string]bool{"l1": true},
				}
				quiet := slog.New(slog.DiscardHandler)
				srv := servedOnce(t, nodeplane.Handler(quiet, nodeplane.New(quiet, deployment, time.Minute), store, nil))
				client := dial(t, srv.URL)

				ask := func() int {
					t.Helper()

					body, err := json.Marshal(tc.body)
					if err != nil {
						t.Fatalf("encode the request: %v", err)
					}

					req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
						srv.URL+"/v1/nodes/n1/leases/l1/"+route, bytes.NewReader(body))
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

				// DONE FIRST, so the refusal below is the ledger's and not the request's.
				if got := ask(); got != http.StatusNoContent {
					t.Fatalf("a change that was made is answered %d, want %d", got, http.StatusNoContent)
				}

				tc.set(store)

				if got := ask(); got != http.StatusGatewayTimeout {
					t.Errorf("a change that %s is answered %d, want %d", ending, got, http.StatusGatewayTimeout)
				}
			})
		}
	}
}

// A POLL ITS NODE LEFT IS ANSWERED NOTHING: it asked for no change, and an error would be a failure
// in the node's log for every window that closed.
func TestAPollThatEndedIsAnsweredNothing(t *testing.T) {
	t.Parallel()

	quiet := slog.New(slog.DiscardHandler)
	h := nodeplane.Handler(quiet, nodeplane.New(quiet, deployment, time.Minute), &fakeStore{}, nil)
	client := dial(t, servedOnce(t, h).URL)

	left, cancel := context.WithCancel(t.Context())
	cancel()

	closed, done := context.WithDeadline(t.Context(), time.Unix(1, 0))
	defer done()

	for ending, ctx := range map[string]context.Context{"whose node left": left, "whose window closed": closed} {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/nodes/n1/poll", http.NoBody)
		req.Header.Set(nodeapi.HeaderIncarnation, client.Incarnation())

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
			t.Errorf("a poll %s is answered %d %q, want nothing", ending, rec.Code, rec.Body)
		}
	}
}

// AND A NODE READS IT AS AN ERROR THAT SAYS NOTHING ABOUT ITS LEASE. Every release ends a machine, lets
// a hold go or leaves the fleet only on one of the named errors, and asks again after any other
// (TestTendReportsAnUnreachableLedger), so a slow ledger must be none of them.
func TestAChangeThatRanOutOfTimeSaysNothingOfTheLease(t *testing.T) {
	t.Parallel()

	failed := fmt.Errorf("write the ledger: %w", context.DeadlineExceeded)
	store := &fakeStore{
		lease:    &alloc.Lease{ID: "l1", Tier: "billet-2vcpu", Node: "n1", Epoch: 1, RequestID: 7},
		launched: map[string]bool{"l1": true},
		bindErr:  failed, heartbeatErr: failed, failureErr: failed, resizeErr: failed, releaseErr: failed,
	}
	quiet := slog.New(slog.DiscardHandler)
	srv := servedOnce(t, nodeplane.Handler(quiet, nodeplane.New(quiet, deployment, time.Minute), store, nil))
	c := dial(t, srv.URL)

	for call, err := range map[string]error{
		"bind":      c.Bind(t.Context(), "l1", 1, "n1"),
		"heartbeat": c.Heartbeat(t.Context(), "l1", 1),
		"failure":   c.MarkFailure(t.Context(), "l1", 1, alloc.LaunchFailedReason),
		"resize":    c.Resize(t.Context(), "l1", 1, "m7i.xlarge", 4, 16*config.GiB),
		"release":   c.Release(t.Context(), "l1", 1, alloc.PhaseDone),
	} {
		if err == nil {
			t.Errorf("%s was taken for done", call)
		}

		for _, named := range []error{
			alloc.ErrLeaseNotFound, alloc.ErrFenced, alloc.ErrForceRelease, alloc.ErrNoCapacity, alloc.ErrConflict,
			dispatch.ErrHeldElsewhere, dispatch.ErrCustody,
			nodeclient.ErrUnregistered, nodeclient.ErrSuperseded, nodeclient.ErrRefused, nodeclient.ErrUnauthenticated,
		} {
			if errors.Is(err, named) {
				t.Errorf("%s = %v, which a node reads as %q", call, err, named)
			}
		}
	}
}
