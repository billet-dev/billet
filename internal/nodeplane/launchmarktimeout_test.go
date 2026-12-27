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
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// A LEASE THAT WAS NOT MARKED LAUNCHING IS NEVER ANSWERED AS MARKED: the node starts a machine on that
// answer, and a machine whose lease the ledger never saw launch is an orphan to the node's next
// process, which destroys it. Asked as this node asks and as an earlier one, which took any status
// under 300 for done.
func TestALaunchMarkThatRanOutOfTimeIsNotDone(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		mark, guard error
		done        bool
	}{
		"the ledger ran out of time": {mark: fmt.Errorf("mark the lease: %w", context.DeadlineExceeded)},
		"the mark was cancelled":     {mark: fmt.Errorf("mark the lease: %w", context.Canceled)},
		"the check of who holds the lease ran out": {
			guard: fmt.Errorf("read the lease: %w", context.DeadlineExceeded)},
		"the ledger refused": {mark: errors.New("the disk is full")},
		"it was marked":      {done: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store := &fakeStore{
				advanceErr: tc.mark, leaseErr: tc.guard,
				lease:    &alloc.Lease{ID: "l1", Tier: "billet-2vcpu", Node: "n1", Epoch: 1, RequestID: 7},
				launched: map[string]bool{"l1": true},
			}
			log := slog.New(slog.DiscardHandler)
			srv := httptest.NewServer(nodeplane.Handler(log, nodeplane.New(log, deployment, time.Minute), store, nil))
			t.Cleanup(srv.Close)

			client := dial(t, srv.URL)

			if err := client.Advance(t.Context(), "l1", 1, alloc.PhaseLaunching); (err == nil) != tc.done {
				t.Errorf("Advance = %v, want done %t", err, tc.done)
			}

			body, err := json.Marshal(nodeapi.AdvanceRequest{Epoch: 1, Phase: string(alloc.PhaseLaunching)})
			if err != nil {
				t.Fatalf("encode the request: %v", err)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
				srv.URL+"/v1/nodes/n1/leases/l1/advance", bytes.NewReader(body))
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
			if (resp.StatusCode < 300) != tc.done {
				t.Errorf("an earlier node is answered %d, want done %t", resp.StatusCode, tc.done)
			}
		})
	}
}
