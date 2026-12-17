package e2e

import (
	"testing"

	"github.com/billet-dev/billet/internal/provider/simulated"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// A STARTED WORKSPACE IS CHARGED THE SIZE ITS LAUNCH READ ITS CHECKOUT AT (#516), through the
// plane, the wire and the node as they run: nothing is charged before its start, and the launch's
// read of the checkout it created is recorded once it runs.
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
		t.Fatalf("a workspace not yet started was charged %d", ws.VolumeBytes)
	}

	// CHARGED BY THE TIME IT RUNS: the size is recorded with its compute's start, which comes before
	// the workspace is running.
	if got := awaitWorkspace(t, s, ws.ID, workspace.StateRunning); got.VolumeBytes != size {
		t.Fatalf("a running workspace is charged %d for its checkout, want the %d its launch read", got.VolumeBytes,
			size)
	}
}
