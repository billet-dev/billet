package nodeplane

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// A WORKSPACE'S HOME IS ASKED ONLY OF A PROCESS THAT ASKS IT (#1158): its stream's floor is
// VersionWorkspaceHome, on the interactive channel, and it reaches a restored fork's guest,
// which only a process proving its forks unique may be asked.
func TestAHomesStreamIsOpenedOnlyAtItsWire(t *testing.T) {
	t.Parallel()

	if got := minStreamWire(nodeapi.StreamWorkspaceHome); got != nodeapi.VersionWorkspaceHome {
		t.Errorf("a home's stream needs wire %d, want %d", got, nodeapi.VersionWorkspaceHome)
	}

	if !workspaceStream(nodeapi.StreamWorkspaceHome) {
		t.Error("a home's stream is not held to a workspace's guest's rules")
	}

	if got := nodeapi.StreamClass(nodeapi.StreamWorkspaceHome); got != nodeapi.ChannelInteractive {
		t.Errorf("a home's stream is carried on the %s channel, want interactive", got)
	}
}

// A HOME'S STREAM GOES ONLY TO A PROCESS AT WIRE 141 (#1158), opened through the plane itself: one at
// 140, which asks a stack and an agent, is refused before anything is sent, so the plane says the
// node is too old rather than that the home answers; one at 141 is opened.
func TestAHomesStreamIsRefusedBelowItsWireAndOpenedAtIt(t *testing.T) {
	t.Parallel()

	if nodeapi.VersionWorkspaceHome != 141 {
		t.Fatalf("the home's stream is at wire %d, want 141, the version it was added at",
			nodeapi.VersionWorkspaceHome)
	}

	open := nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceHome, Compute: "compute-1"}

	p := aPlaneWithNode()
	p.nodes["n1"].wireVersion = 140
	p.publishRegistration(p.nodes["n1"])

	c, node := dialled(t, "incarnation-1")
	p.channels.install(t.Context(), interactive, c, p.registrationOf("n1"))

	if _, err := p.OpenNodeStream(t.Context(), "n1", open); !errors.Is(err, ErrChannelTooOld) {
		t.Errorf("a home's stream to a process at 140 answered %v, want ErrChannelTooOld", err)
	}

	if n := node.opens.Load(); n != 0 {
		t.Errorf("a process at 140 was sent %d opens, want none", n)
	}

	p = aPlaneWithNode()
	p.nodes["n1"].wireVersion = 141
	p.publishRegistration(p.nodes["n1"])

	c, node = dialled(t, "incarnation-1")
	p.channels.install(t.Context(), interactive, c, p.registrationOf("n1"))

	stream, err := p.OpenNodeStream(t.Context(), "n1", open)
	if err != nil {
		t.Fatalf("a home's stream to a process at 141: %v", err)
	}

	_ = stream.Close()

	if n := node.opens.Load(); n != 1 {
		t.Errorf("a process at 141 was sent %d opens, want one", n)
	}
}
