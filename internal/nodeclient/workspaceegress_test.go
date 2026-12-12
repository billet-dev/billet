package nodeclient

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// egressPlane answers a registration at version and records each workspace egress report, decoded as
// strictly as a plane does.
type egressPlane struct {
	version int

	mu      sync.Mutex
	reports []nodeapi.WorkspaceEgressRequest
}

func (p *egressPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	switch r.URL.Path {
	case "/v1/register":
		if err := json.NewEncoder(w).Encode(nodeapi.RegisterResponse{
			Version: p.version, LeaseTTLSeconds: 60, PollSeconds: 30,
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	case "/v1/nodes/n1/workspace-egress":
		if r.Method != http.MethodPost {
			http.Error(w, "the route is POST", http.StatusMethodNotAllowed)

			return
		}

		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()

		var report nodeapi.WorkspaceEgressRequest
		if err := dec.Decode(&report); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		p.mu.Lock()
		p.reports = append(p.reports, report)
		p.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
	}
}

func (p *egressPlane) sent() []nodeapi.WorkspaceEgressRequest {
	p.mu.Lock()
	defer p.mu.Unlock()

	return slices.Clone(p.reports)
}

// A WORKSPACE EGRESS REPORT GOES ONLY TO A PLANE WITH THE ROUTE (#1484), each closed compute with its
// reason, in order; before a registration it is said to be unregistered, never lost silently.
func TestAWorkspaceEgressReportGoesOnlyToAPlaneWithTheRoute(t *testing.T) {
	t.Parallel()

	c := strings.Repeat("c", 32)
	report := alloc.WorkspaceEgressReport{Closed: map[string]workspace.EgressClosedWhy{}, Served: []string{c}}

	// EIGHT CLOSED, so an order the map gave is never the sorted one by chance.
	var sorted []nodeapi.WorkspaceEgressClosed
	for _, d := range "01234567" {
		id, why := strings.Repeat(string(d), 32), workspace.EgressRulesUnrestored
		if d%2 == 1 {
			why = workspace.EgressRecordUnread
		}

		report.Closed[id] = why
		sorted = append(sorted, nodeapi.WorkspaceEgressClosed{Compute: id, Reason: string(why)})
	}

	for version, want := range map[int]int{nodeapi.VersionWorkspaceEgress - 1: 0, nodeapi.VersionWorkspaceEgress: 1} {
		plane := &egressPlane{version: version}
		srv := httptest.NewServer(plane)
		t.Cleanup(srv.Close)

		cl, err := New(Options{Base: srv.URL, Node: "n1"})
		if err != nil {
			t.Fatalf("new client: %v", err)
		}

		if err := cl.ReportWorkspaceEgress(t.Context(), report); !errors.Is(err, errUnregistered) {
			t.Fatalf("v%d: before registering: %v", version, err)
		}

		if err := cl.Register(t.Context(), Registration{}); err != nil {
			t.Fatalf("register: %v", err)
		}

		if err := cl.ReportWorkspaceEgress(t.Context(), report); err != nil {
			t.Fatalf("v%d: ReportWorkspaceEgress: %v", version, err)
		}

		got := plane.sent()
		if len(got) != want {
			t.Fatalf("v%d: the plane heard %d reports, want %d", version, len(got), want)
		}

		if want == 0 {
			continue
		}

		if !slices.Equal(got[0].Closed, sorted) || !slices.Equal(got[0].Served, []string{c}) {
			t.Fatalf("v%d: the plane heard %+v", version, got[0])
		}
	}
}
