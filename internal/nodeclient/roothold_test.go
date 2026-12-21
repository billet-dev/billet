package nodeclient

import (
	"context"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// rootRefusingCompute answers every workspace command as a build its node refused for its root.
type rootRefusingCompute struct{ workspaceCompute }

func (rootRefusingCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{Error: "over", Workspace: &nodeapi.WorkspaceResult{NothingStarted: true,
		RootRefused: nodeapi.RootOverReservation, RootNeeded: 12 << 30, RootGeneration: "ubuntu@g1"}}
}

// A BUILD'S ROOT REFUSAL IS SAID ONLY ON THE WIRE THAT CARRIES IT (VersionGoldenRootHold, #516 stage 4c): below
// it the answer is nothing started alone; at it, why, what it needs and the generation.
func TestABuildsRootRefusalIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "g1", Kind: nodeapi.CommandGoldenBuild,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("c", 32)}}

	for wire, said := range map[int]bool{
		nodeapi.VersionGoldenRootHold - 1: false,
		nodeapi.VersionGoldenRootHold:     true,
	} {
		res := execute(t.Context(), rootRefusingCompute{}, cmd, false, wire)
		if res.Workspace == nil || !res.Workspace.NothingStarted {
			t.Fatalf("wire %d: answered %+v (%s), want nothing started", wire, res.Workspace, res.Error)
		}

		w := res.Workspace
		got := w.RootRefused != "" || w.RootNeeded != 0 || w.RootGeneration != ""

		if got != said || (said && (w.RootRefused != nodeapi.RootOverReservation || w.RootNeeded != 12<<30 ||
			w.RootGeneration != "ubuntu@g1")) {
			t.Errorf("wire %d: said %q, %d, %q; want said %t whole", wire, w.RootRefused, w.RootNeeded,
				w.RootGeneration, said)
		}
	}
}
