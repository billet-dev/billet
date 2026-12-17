package e2e

import (
	"testing"

	"github.com/billet-dev/billet/internal/provider/simulated"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// A STARTED WORKSPACE IS CHARGED THE SIZE ITS LAUNCH READ ITS CHECKOUT AT (#516), through the
// plane, the wire and the node as they run: its node registered saying no size, so placement
// charged one the ledger cannot tell, and the launch's read of the checkout it created replaces it.
func TestAStartedWorkspaceIsChargedTheSizeItsCheckoutWasReadAt(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}

	s := newStack(t, workspaceStackOpts(host, gate)...)
	stop := s.run(t)
	defer stop()

	golden := buildGolden(t, s)

	const size = int64(48) << 30

	host.SetCheckoutBytes(size)

	ws, err := s.scheduler.Workspaces().Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "sized",
		GoldenID: golden.ID, By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if ws.VolumeBytes != 0 {
		t.Fatalf("a workspace placed on a node that said no size was charged %d", ws.VolumeBytes)
	}

	awaitWorkspace(t, s, ws.ID, workspace.StateRunning)

	waitUntil(t, "the checkout's size to be charged", func() bool {
		return workspaceIn(t, s, ws.ID).VolumeBytes == size
	})
}
