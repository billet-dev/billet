package nodeplane

import (
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// A WORKSPACE'S STACK IS ASKED ONLY OF A PROCESS THAT ASKS IT (#518): its stream's floor is
// VersionWorkspaceStack, on the interactive channel, and it reaches a restored fork's guest,
// which only a process proving its forks unique may be asked.
func TestAStacksStreamIsOpenedOnlyAtItsWire(t *testing.T) {
	t.Parallel()

	if got := minStreamWire(nodeapi.StreamWorkspaceStack); got != nodeapi.VersionWorkspaceStack {
		t.Errorf("a stack's stream needs wire %d, want %d", got, nodeapi.VersionWorkspaceStack)
	}

	if !workspaceStream(nodeapi.StreamWorkspaceStack) {
		t.Error("a stack's stream is not held to a workspace's guest's rules")
	}

	if got := nodeapi.StreamClass(nodeapi.StreamWorkspaceStack); got != nodeapi.ChannelInteractive {
		t.Errorf("a stack's stream is carried on the %s channel, want interactive", got)
	}
}
