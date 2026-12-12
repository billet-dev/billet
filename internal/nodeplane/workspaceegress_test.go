package nodeplane_test

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// ONLY THE PROCESS REGISTERED HERE NOW IS HEARD (#1484): a report under another incarnation, or from a
// node this plane holds no registration for, keeps nothing.
func TestAWorkspaceEgressReportFromAnotherProcessIsRefused(t *testing.T) {
	t.Parallel()

	postAs := func(t *testing.T, base, path, incarnation string, body any) int {
		t.Helper()

		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}

		req.Header.Set(nodeapi.HeaderIncarnation, incarnation)

		resp, err := wireClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		return resp.StatusCode
	}

	report := nodeapi.WorkspaceEgressRequest{Served: []string{strings.Repeat("b", 32)}}

	for name, tc := range map[string]struct {
		register    bool
		incarnation string
		status      int
	}{
		"the process registered": {true, "registered", http.StatusNoContent},
		"another process":        {true, "another", http.StatusConflict},
		"no registration":        {false, "registered", 0},
	} {
		store := &fakeStore{}
		_, base := serve(t, store)

		if tc.register {
			if got := postAs(t, base, "/v1/register", "registered", nodeapi.RegisterRequest{
				MinVersion: nodeapi.MinVersion, Version: nodeapi.VersionWorkspaceEgress, Incarnation: "registered",
				Node: "n1", Provider: config.ProviderDocker, GuestOS: []config.GuestOS{config.GuestLinux},
				Deployment: deployment, VCPU: testNodeVCPU, Memory: testNodeMemory,
			}); got != http.StatusOK {
				t.Fatalf("%s: register: status %d", name, got)
			}
		}

		got := postAs(t, base, "/v1/nodes/n1/workspace-egress", tc.incarnation, report)

		store.mu.Lock()
		kept := len(store.egressReports)
		store.mu.Unlock()

		switch {
		case tc.status == http.StatusNoContent && (got != tc.status || kept != 1):
			t.Errorf("%s: answered %d and kept %d, want it kept", name, got, kept)
		case tc.status != http.StatusNoContent && (got == http.StatusNoContent || kept != 0):
			t.Errorf("%s: answered %d and kept %d, want it refused", name, got, kept)
		case tc.status != 0 && got != tc.status:
			t.Errorf("%s: answered %d, want %d", name, got, tc.status)
		}
	}
}

// THE ROUTE KEEPS WHAT A NODE SAYS OF ITS WORKSPACES' EGRESS UNDER ITS NAME, AND REFUSES A REPORT THAT
// IS NOT ONE WHOLE (#1484): a reason outside the closed set, a compute named twice, or one that is no
// compute keeps nothing.
func TestTheRouteKeepsAWorkspaceEgressReportAndRefusesOneThatIsNot(t *testing.T) {
	t.Parallel()

	closed, served := strings.Repeat("a", 32), strings.Repeat("b", 32)

	for name, tc := range map[string]struct {
		body   nodeapi.WorkspaceEgressRequest
		status int
	}{
		"a report": {nodeapi.WorkspaceEgressRequest{
			Closed: []nodeapi.WorkspaceEgressClosed{{Compute: closed, Reason: "rules_unrestored"}},
			Served: []string{served},
		}, http.StatusNoContent},
		"an unknown reason": {nodeapi.WorkspaceEgressRequest{
			Closed: []nodeapi.WorkspaceEgressClosed{{Compute: closed, Reason: "flushed"}},
		}, http.StatusBadRequest},
		"a compute twice": {nodeapi.WorkspaceEgressRequest{Closed: []nodeapi.WorkspaceEgressClosed{
			{Compute: closed, Reason: "rules_unrestored"}, {Compute: closed, Reason: "record_unread"},
		}}, http.StatusBadRequest},
		"no compute": {nodeapi.WorkspaceEgressRequest{Served: []string{"../etc"}}, http.StatusBadRequest},
	} {
		store := &fakeStore{}
		post := planeAt(t, store, nodeapi.VersionWorkspaceEgress)

		if got := post("/v1/nodes/n1/workspace-egress", tc.body); got != tc.status {
			t.Errorf("%s: status %d, want %d", name, got, tc.status)

			continue
		}

		store.mu.Lock()
		reports, nodes := slices.Clone(store.egressReports), slices.Clone(store.egressNodes)
		store.mu.Unlock()

		if tc.status != http.StatusNoContent {
			if len(reports) != 0 {
				t.Errorf("%s: kept %+v", name, reports)
			}

			continue
		}

		if len(reports) != 1 || !slices.Equal(nodes, []string{"n1"}) ||
			!maps.Equal(reports[0].Closed, map[string]workspace.EgressClosedWhy{closed: workspace.EgressRulesUnrestored}) ||
			!slices.Equal(reports[0].Served, []string{served}) {
			t.Errorf("%s: kept %+v under %v", name, reports, nodes)
		}
	}
}
