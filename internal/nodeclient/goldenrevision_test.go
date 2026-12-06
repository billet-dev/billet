package nodeclient

import (
	"context"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
)

// revisionCompute answers every workspace command refused for a golden too old, saying the
// revision its fork proved.
type revisionCompute struct{ workspaceCompute }

func (revisionCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{Error: "too old", Workspace: &nodeapi.WorkspaceResult{NothingStarted: true,
		GoldenTooOld: true, GoldenRevision: 12}}
}

// A GOLDEN'S REVISION IS SAID ONLY ON THE WIRE THAT CARRIES IT (#1321): a plane below it would
// refuse the whole answer, so the field is left out there, everything else still said.
func TestAGoldensRevisionIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "l1", Kind: nodeapi.CommandWorkspaceLaunch,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), &revisionCompute{}, cmd, false, nodeapi.VersionGoldenRevision-1)
	if below.Workspace == nil || !below.Workspace.GoldenTooOld || below.Workspace.GoldenRevision != 0 {
		t.Errorf("below the revision's wire answered %+v (%s), want too old said and the revision left out",
			below.Workspace, below.Error)
	}

	at := execute(t.Context(), &revisionCompute{}, cmd, false, nodeapi.VersionGoldenRevision)
	if at.Workspace == nil || at.Workspace.GoldenRevision != 12 {
		t.Errorf("at the revision's wire answered %+v (%s), want revision 12", at.Workspace, at.Error)
	}
}
