package app

import (
	"net/http"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/schedule"
)

// THE EDGE CARRIES A CREATE'S TASK TO THE LEDGER (#519): on a deployment whose only host is at
// the workspace wire, below the wire a task's launch needs, a create with no task is placed and
// one with a task is refused, in the edge's words for room only on old hosts, with nothing
// recorded. A task the edge dropped would be placed as the plain one is.
func TestTheEdgeCarriesACreatesTask(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	publishGolden(t, ctl, a, "acme/web", provedOctocat.Repository)
	e := edgeOver(t, a, grantedAccess{})
	owner := api.WorkspaceOwner{Login: "octocat", ID: provedOctocat.User}

	if _, err := e.Create(t.Context(), owner, "acme/web", "plain", "", "", "", "", "", false, nil); err != nil {
		t.Fatalf("a create with no task on a host at the workspace wire: %v", err)
	}

	_, err := e.Create(t.Context(), owner, "acme/web", "tasked", "", "", "", "", "", false,
		&alloc.Task{Prompt: "Fix the flaky test.", Mode: schedule.PermissionAuto})
	if r := refusalOf(t, err); r.Status != http.StatusConflict || !strings.Contains(r.Message, "an operator upgrades") {
		t.Errorf("a tasked create with room only on an older host: %+v", r)
	}

	all, err := a.Workspaces(t.Context(), true, 100)
	if err != nil {
		t.Fatal(err)
	}

	for _, ws := range all {
		if ws.Name == "tasked" {
			t.Error("a refused tasked create recorded its workspace")
		}
	}
}
