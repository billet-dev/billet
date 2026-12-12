package workspaces

import (
	"bytes"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/workspace"
)

// AN OPERATOR IS SHOWN WHY A WORKSPACE HAS NO REPOSITORY TOKEN (#1001), in the words the
// owner is shown, and nothing of a token for one that has its token.
func TestAnOperatorIsShownWhyAWorkspaceHasNoToken(t *testing.T) {
	t.Parallel()

	ws := workspace.Workspace{ID: "w1", Name: "steady", Repository: "acme/web", State: workspace.StateRunning,
		TokenRefusal: workspace.TokenNotCovered}

	var out bytes.Buffer
	printWorkspace(&out, ws, nil, nil)

	if want := "repository token: none: " + workspace.TokenNotCovered.Describe(); !strings.Contains(out.String(),
		want) {
		t.Errorf("show printed %q, want it to say %q", out.String(), want)
	}

	ws.TokenRefusal = ""
	out.Reset()
	printWorkspace(&out, ws, nil, nil)

	if strings.Contains(out.String(), "repository token") {
		t.Errorf("a workspace with its token printed %q", out.String())
	}
}

// AN OPERATOR IS SHOWN A WORKSPACE ITS NODE CLOSED, AND WHY (#1484), only while it runs on the VMM
// its node said so of: one on another VMM shows nothing of it.
func TestShowSaysAWorkspaceItsNodeClosed(t *testing.T) {
	t.Parallel()

	ws := workspace.Workspace{ID: "w1", State: workspace.StateRunning, CurrentCompute: "c1",
		EgressClosed: string(workspace.EgressRecordUnread), EgressClosedSince: "2026-12-12T09:00:00Z",
		EgressClosedCompute: "c1"}

	var out bytes.Buffer

	printWorkspace(&out, ws, nil, nil)

	if !strings.Contains(out.String(), "egress:      since 2026-12-12T09:00:00Z, closed by its node: its node could "+
		"not read what its network rules should be") {
		t.Errorf("a workspace its node closed is shown as %q", out.String())
	}

	ws.CurrentCompute = "c2"
	out.Reset()

	printWorkspace(&out, ws, nil, nil)

	if strings.Contains(out.String(), "egress:") {
		t.Errorf("a workspace on another VMM is shown closed: %q", out.String())
	}

	// NOR ONE NOT RUNNING, whose VMM is stopping or gone, on the compute it was said of.
	ws.CurrentCompute, ws.State = "c1", workspace.StateSuspending
	out.Reset()

	printWorkspace(&out, ws, nil, nil)

	if strings.Contains(out.String(), "egress:") {
		t.Errorf("a workspace not running is shown closed: %q", out.String())
	}
}
