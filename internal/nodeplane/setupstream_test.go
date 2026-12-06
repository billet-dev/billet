package nodeplane

import (
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
)

// A WORKSPACE'S SETUP IS ASKED ONLY OF A PROCESS THAT ASKS IT (#1588): its stream's floor is
// VersionWorkspaceSetup, on the interactive channel, and it reaches a restored fork's guest,
// which only a process proving its forks unique may be asked.
func TestASetupsStreamIsOpenedOnlyAtItsWire(t *testing.T) {
	t.Parallel()

	if got := minStreamWire(nodeapi.StreamWorkspaceSetup); got != nodeapi.VersionWorkspaceSetup {
		t.Errorf("a setup's stream needs wire %d, want %d", got, nodeapi.VersionWorkspaceSetup)
	}

	if !workspaceStream(nodeapi.StreamWorkspaceSetup) {
		t.Error("a setup's stream is not held to a workspace's guest's rules")
	}

	if got := nodeapi.StreamClass(nodeapi.StreamWorkspaceSetup); got != nodeapi.ChannelInteractive {
		t.Errorf("a setup's stream is carried on the %s channel, want interactive", got)
	}
}
