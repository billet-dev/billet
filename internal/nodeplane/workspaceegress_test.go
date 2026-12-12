package nodeplane_test

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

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
