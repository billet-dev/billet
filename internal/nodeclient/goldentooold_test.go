package nodeclient

import (
	"context"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// tooOldCompute answers every workspace command refused, its fork's guest too old for the task.
type tooOldCompute struct{ workspaceCompute }

func (tooOldCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{Error: "too old", Workspace: &nodeapi.WorkspaceResult{NothingStarted: true,
		GoldenTooOld: true}}
}

// A GOLDEN TOO OLD FOR ITS TASK IS SAID ONLY ON THE WIRE THAT CARRIES IT (#1321): a plane below it
// would refuse the whole answer, so the field is left out there, the refusal still said.
func TestAGoldenTooOldIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "l1", Kind: nodeapi.CommandWorkspaceLaunch,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), &tooOldCompute{}, cmd, false, nodeapi.VersionScheduledRuns-1)
	if below.OK || below.Workspace == nil || !below.Workspace.NothingStarted || below.Workspace.GoldenTooOld {
		t.Errorf("below the scheduled runs' wire answered %+v (%s), want refused and the field left out",
			below.Workspace, below.Error)
	}

	at := execute(t.Context(), &tooOldCompute{}, cmd, false, nodeapi.VersionScheduledRuns)
	if at.OK || at.Workspace == nil || !at.Workspace.GoldenTooOld {
		t.Errorf("at the scheduled runs' wire answered %+v (%s), want it said", at.Workspace, at.Error)
	}
}
