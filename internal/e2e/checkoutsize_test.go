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

	// WHAT THE LAUNCH READ ALONE: a find, which reads the same checkout, would otherwise mask one
	// that read nothing.
	host.SetFindsReadCheckouts(false)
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

// A CHECKOUT NO START READ IS MEASURED BY A FIND OF ITS RUNNING VMM (#516), through the plane, the
// wire and the node as they run: a workspace whose launch read no size (one that launched before
// sizes were read) is charged a size the ledger cannot tell, and the plane's periodic find of its
// VMM reads the checkout it holds and records it.
func TestAFindMeasuresACheckoutNoStartRead(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}

	s := newStack(t, workspaceStackOpts(host, gate)...)
	stop := s.run(t)
	defer stop()

	golden := buildGolden(t, s)

	ws, err := s.scheduler.Workspaces().Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "unread",
		GoldenID: golden.ID, By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if got := awaitWorkspace(t, s, ws.ID, workspace.StateRunning); got.VolumeBytes != 0 {
		t.Fatalf("a workspace whose launch read no size is charged %d", got.VolumeBytes)
	}

	const size = int64(40) << 30

	if err := host.SetVolumeBytes(ws.Volume, size); err != nil {
		t.Fatalf("SetVolumeBytes: %v", err)
	}

	waitUntil(t, "a find to read the checkout's size", func() bool {
		return workspaceIn(t, s, ws.ID).VolumeBytes == size
	})
}

// A FIND OF A RUNNING WORKSPACE'S VMM RECORDS ITS GOLDEN'S DISK SIZE (#516), through the plane, the wire
// and the node as they run: the root it holds is a clone of its golden's disk, which charges every
// workspace of the golden for its root.
func TestAFindRecordsAGoldensDiskFromAWorkspacesRoot(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}

	s := newStack(t, workspaceStackOpts(host, gate)...)
	stop := s.run(t)
	defer stop()

	golden := buildGolden(t, s)

	if golden.DiskBytes != 0 {
		t.Fatalf("a golden none of whose VMMs was read has its disk at %d", golden.DiskBytes)
	}

	const size = int64(8) << 30

	host.SetRootBytes(size)

	ws, err := s.scheduler.Workspaces().Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "rooted",
		GoldenID: golden.ID, By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	awaitWorkspace(t, s, ws.ID, workspace.StateRunning)

	waitUntil(t, "a find to read the golden's disk", func() bool {
		g, err := s.alloc.Golden(t.Context(), golden.ID)

		return err == nil && g.DiskBytes == size
	})

	// AND WHAT IT SAYS OF THE SUSPENSION ITS VMM STILL HOLDS, which charges the workspace's disks twice.
	host.SetSuspensionHeld(true)

	waitUntil(t, "a find to record the held suspension", func() bool {
		return workspaceIn(t, s, ws.ID).SuspensionHeld
	})

	host.SetSuspensionHeld(false)

	waitUntil(t, "a find to let go of the held suspension", func() bool {
		return !workspaceIn(t, s, ws.ID).SuspensionHeld
	})
}

// A GOLDEN IS PUBLISHED WITH ITS DISK READ AT ITS CAPTURE (#516), from its builder's root, through the
// plane, the wire and the node as they run: the first workspace of it is admitted under a storage limit
// without waiting for a find of one of its own.
func TestAGoldenIsPublishedWithItsDiskReadAtItsCapture(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}

	s := newStack(t, workspaceStackOpts(host, gate)...)
	stop := s.run(t)
	defer stop()

	const size = int64(8) << 30

	host.SetRootBytes(size)

	golden := buildGolden(t, s)

	if golden.State != workspace.GoldenPublished || golden.DiskBytes != size {
		t.Fatalf("a golden whose builder's root was read at its capture is %s with its disk at %d, want "+
			"published at %d", golden.State, golden.DiskBytes, size)
	}
}
