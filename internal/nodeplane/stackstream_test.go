package nodeplane

import (
	"errors"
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

// A STACK'S STREAM GOES ONLY TO A PROCESS AT WIRE 129 (#518), opened through the plane itself: one at
// 128, which asks a setup and an agent, is refused before anything is sent, so the plane says the
// node is too old rather than that no stack started; one at 129 is opened.
func TestAStacksStreamIsRefusedBelowItsWireAndOpenedAtIt(t *testing.T) {
	t.Parallel()

	if nodeapi.VersionWorkspaceStack != 129 {
		t.Fatalf("the stack's stream is at wire %d, want 129, the version it was added at",
			nodeapi.VersionWorkspaceStack)
	}

	open := nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceStack, Compute: "compute-1"}

	p := aPlaneWithNode()
	p.nodes["n1"].wireVersion = 128
	p.publishRegistration(p.nodes["n1"])

	c, node := dialled(t, "incarnation-1")
	p.channels.install(t.Context(), interactive, c, p.registrationOf("n1"))

	if _, err := p.OpenNodeStream(t.Context(), "n1", open); !errors.Is(err, ErrChannelTooOld) {
		t.Errorf("a stack's stream to a process at 128 answered %v, want ErrChannelTooOld", err)
	}

	if n := node.opens.Load(); n != 0 {
		t.Errorf("a process at 128 was sent %d opens, want none", n)
	}

	p = aPlaneWithNode()
	p.nodes["n1"].wireVersion = 129
	p.publishRegistration(p.nodes["n1"])

	c, node = dialled(t, "incarnation-1")
	p.channels.install(t.Context(), interactive, c, p.registrationOf("n1"))

	stream, err := p.OpenNodeStream(t.Context(), "n1", open)
	if err != nil {
		t.Fatalf("a stack's stream to a process at 129: %v", err)
	}

	_ = stream.Close()

	if n := node.opens.Load(); n != 1 {
		t.Errorf("a process at 129 was sent %d opens, want one", n)
	}
}
