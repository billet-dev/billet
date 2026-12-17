package nodeclient

import (
	"context"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// unwoundCompute answers every workspace command refused, its build's capture never to be made.
type unwoundCompute struct{ workspaceCompute }

func (unwoundCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{Error: "unwound", Workspace: &nodeapi.WorkspaceResult{CaptureUnwound: true}}
}

// A CAPTURE THAT CAN NEVER BE MADE IS SAID ONLY ON THE WIRE THAT CARRIES IT (#1434): a plane below
// it would refuse the whole answer, so the field is left out there, the refusal still said.
func TestACaptureUnwoundIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "l1", Kind: nodeapi.CommandGoldenCapture,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), &unwoundCompute{}, cmd, false, nodeapi.VersionCaptureUnwound-1)
	if below.OK || below.Workspace == nil || below.Workspace.CaptureUnwound || below.Error == "" {
		t.Errorf("below the capture-unwound wire answered %+v (%s), want refused and the field left out",
			below.Workspace, below.Error)
	}

	at := execute(t.Context(), &unwoundCompute{}, cmd, false, nodeapi.VersionCaptureUnwound)
	if at.OK || at.Workspace == nil || !at.Workspace.CaptureUnwound {
		t.Errorf("at the capture-unwound wire answered %+v (%s), want it said", at.Workspace, at.Error)
	}
}

// unfitCompute answers every workspace command refused, its build's guest unfit at its hold.
type unfitCompute struct{ workspaceCompute }

func (unfitCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{Error: "unfit", Workspace: &nodeapi.WorkspaceResult{CaptureUnfit: nodeapi.UnfitWarm}}
}

// AN UNFIT CAPTURE IS SAID ONLY ON THE WIRE THAT CARRIES IT (#2157): a plane below it would refuse
// the whole answer, so the field is left out there, the refusal still said.
func TestACaptureUnfitIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "l1", Kind: nodeapi.CommandGoldenCapture,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), &unfitCompute{}, cmd, false, nodeapi.VersionCaptureUnfit-1)
	if below.OK || below.Workspace == nil || below.Workspace.CaptureUnfit != "" || below.Error == "" {
		t.Errorf("below the capture-unfit wire answered %+v (%s), want refused and the field left out",
			below.Workspace, below.Error)
	}

	at := execute(t.Context(), &unfitCompute{}, cmd, false, nodeapi.VersionCaptureUnfit)
	if at.OK || at.Workspace == nil || at.Workspace.CaptureUnfit != nodeapi.UnfitWarm {
		t.Errorf("at the capture-unfit wire answered %+v (%s), want it said", at.Workspace, at.Error)
	}
}
