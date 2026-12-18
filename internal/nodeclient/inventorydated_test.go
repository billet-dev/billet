package nodeclient_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
)

// A CLIENT KEEPS THE PLANE'S NEWEST MARKER AND SENDS IT BACK ONLY WHERE THE PLANE READS IT (#1163).
//
// From VersionInventoryDated a registration's answer gives the client a marker, a reconciliation
// carries back the one it was handed, and that reconciliation's answer moves it on. Below the
// version the client holds none and sends no field, which an older plane's strict decoder refuses.
func TestAClientKeepsThePlanesMarkerAndSendsItOnlyWhereItIsRead(t *testing.T) {
	t.Parallel()

	registered := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)
	reconciled := registered.Add(time.Minute)

	for _, version := range []int{nodeapi.VersionInventoryDated - 1, nodeapi.VersionInventoryDated} {
		dated := version >= nodeapi.VersionInventoryDated

		var (
			mu   sync.Mutex
			sent []string
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")

			res := any(nil)

			switch r.URL.Path {
			case "/v1/register":
				answer := nodeapi.RegisterResponse{Version: version, LeaseTTLSeconds: 60, PollSeconds: 30}
				if dated {
					answer.ListedAfter = nodeapi.FormatListedAfter("plane-1", registered)
				}

				res = answer
			case "/v1/nodes/n1/reconcile":
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read the reconciliation: %v", err)
				}

				mu.Lock()
				sent = append(sent, string(body))
				mu.Unlock()

				answer := nodeapi.ReconcileResponse{}
				if dated {
					answer.ListedAfter = nodeapi.FormatListedAfter("plane-1", reconciled)
				}

				res = answer
			case "/v1/nodes/n1/poll":
				// A SWEEP CARRIES ITS MARKER AT EVERY VERSION, so a client below the version holds one too.
				res = nodeapi.Command{ID: "c1", Kind: nodeapi.CommandSweep,
					ListedAfter: nodeapi.FormatListedAfter("plane-1", registered)}
			default:
				t.Errorf("asked %s", r.URL)
			}

			if err := json.NewEncoder(w).Encode(res); err != nil {
				t.Errorf("answer %s: %v", r.URL, err)
			}
		}))
		t.Cleanup(srv.Close)

		c, err := nodeclient.New(nodeclient.Options{Base: srv.URL, Node: "n1"})
		if err != nil {
			t.Fatalf("new client: %v", err)
		}

		if err := c.Register(t.Context(), testRegistration()); err != nil {
			t.Fatalf("v%d: register: %v", version, err)
		}

		mark := c.InventoryMark()

		switch {
		case dated && !mark.Equal(registered):
			t.Fatalf("v%d: after registering the client's mark is %v, want the registration's %v", version, mark,
				registered)
		case !dated && !mark.IsZero():
			t.Fatalf("v%d: after registering the client's mark is %v, want none", version, mark)
		}

		// BELOW THE VERSION THE CLIENT HOLDS A MARKER ALL THE SAME, a polled sweep's, so it is seen to
		// hold it back rather than to have nothing to send.
		if !dated {
			if _, _, err := c.Poll(t.Context()); err != nil {
				t.Fatalf("v%d: poll: %v", version, err)
			}

			if mark = c.InventoryMark(); !mark.Equal(registered) {
				t.Fatalf("v%d: after a polled sweep the client's mark is %v, want the sweep's %v", version, mark,
					registered)
			}
		}

		if _, err := c.Reconcile(t.Context(), "n1", []string{"l1"}, mark); err != nil {
			t.Fatalf("v%d: reconcile: %v", version, err)
		}

		mu.Lock()
		body := sent[0]
		mu.Unlock()

		hasField := strings.Contains(body, `"listed_after"`)
		if want := `"listed_after":"` + nodeapi.FormatListedAfter("plane-1", registered) + `"`; dated && !strings.Contains(body, want) {
			t.Errorf("v%d: the reconciliation sent %s, want the mark it was handed, %s", version, body, want)
		}

		if !dated && hasField {
			t.Errorf("v%d: the reconciliation sent %s to a plane whose strict decoder refuses listed_after", version,
				body)
		}

		if after := c.InventoryMark(); dated && !after.Equal(reconciled) {
			t.Errorf("v%d: after the reconciliation's answer the mark is %v, want %v", version, after, reconciled)
		}
	}
}

// A POLLED SWEEP'S MARKER IS HELD AS IT ARRIVES (#1163), the last received whatever its time, so the
// sweep it starts dates its list by it.
func TestAPolledSweepsMarkerIsHeld(t *testing.T) {
	t.Parallel()

	registered := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)
	// EARLIER THAN THE REGISTRATION'S, so the mark held is seen to be the last received, never the greatest.
	queued := registered.Add(-time.Minute)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		var res any

		switch r.URL.Path {
		case "/v1/register":
			res = nodeapi.RegisterResponse{Version: nodeapi.VersionInventoryDated, LeaseTTLSeconds: 60, PollSeconds: 30,
				ListedAfter: nodeapi.FormatListedAfter("plane-1", registered)}
		case "/v1/nodes/n1/poll":
			res = nodeapi.Command{ID: "c1", Kind: nodeapi.CommandSweep, ListedAfter: nodeapi.FormatListedAfter("plane-1", queued)}
		default:
			t.Errorf("asked %s", r.URL)
		}

		if err := json.NewEncoder(w).Encode(res); err != nil {
			t.Errorf("answer %s: %v", r.URL, err)
		}
	}))
	t.Cleanup(srv.Close)

	c, err := nodeclient.New(nodeclient.Options{Base: srv.URL, Node: "n1"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	if err := c.Register(t.Context(), testRegistration()); err != nil {
		t.Fatalf("register: %v", err)
	}

	cmd, ok, err := c.Poll(t.Context())
	if err != nil || !ok || cmd.Kind != nodeapi.CommandSweep {
		t.Fatalf("poll: %+v, %v, %v", cmd, ok, err)
	}

	if mark := c.InventoryMark(); !mark.Equal(queued) {
		t.Errorf("after a polled sweep the client's mark is %v, want the sweep's %v", mark, queued)
	}
}
