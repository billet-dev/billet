package e2e

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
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

// A STORAGE LIMIT ADMITS A CREATE BY WHAT ITS DISKS MAY HOLD, END TO END (#516): its node registers the
// size it creates a checkout at, its golden's capture reads its disk, and the deployment's limit admits
// a workspace whose checkout and root fit beside the golden's disk and refuses, for storage, the next one
// that fits only if one of them is left out: the open workspace's root, the new one's, and the golden's
// own disk are all summed (#516 stage 4).
func TestAStorageLimitAdmitsACreateByWhatItsDisksMayHold(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}

	const checkout, root = int64(32) << 30, int64(8) << 30

	// SAID BEFORE THE NODE REGISTERS, which is when it says its checkout size.
	host.SetCheckoutBytes(checkout)
	host.SetRootBytes(root)

	s := newStack(t, append(workspaceStackOpts(host, gate), withAlsoConfigure(func(c *config.Config) {
		c.Server.Workspaces.MaxStorage = config.ByteSize(2*checkout + 2*root)
	}))...)
	stop := s.run(t)
	defer stop()

	// ITS FIRST BUILD IS REFUSED BY ITS NODE WITH ITS ROOT'S SIZE, AND THE ONE AFTER RESERVES IT (#516 stage
	// 4c): admitted against the limit before anything of it was cloned.
	golden := buildGolden(t, s)
	if golden.DiskBytes != root || !golden.RootHeld || golden.ReservedBytes != root {
		t.Fatalf("the golden was published with its disk at %d, reserving %d (held %t), want %d held", golden.DiskBytes,
			golden.ReservedBytes, golden.RootHeld, root)
	}

	create := func(name string) (workspace.Workspace, error) {
		return s.scheduler.Workspaces().Create(t.Context(), workspacectl.CreateRequest{
			Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: name,
			GoldenID: golden.ID, By: "octocat",
		})
	}

	first, err := create("fits")
	if err != nil {
		t.Fatalf("a create whose checkout and root fit the limit: %v", err)
	}

	if _, err := create("past"); !errors.Is(err, alloc.ErrStorageCap) {
		t.Fatalf("a create past the limit answered %v, want a refusal for storage", err)
	}

	if got := workspaceIn(t, s, first.ID); got.State == workspace.StateFailed {
		t.Errorf("the refusal touched the workspace it summed: %s", got.State)
	}
}

// A STORE SAYS WHAT A GOLDEN HOLDS IN IT, WITH NO VMM RUNNING (#516 stage 4), through the plane, the wire
// and the node as they run: a golden whose capture read no disk, as one from before its disk was read, is
// measured by the plane's pass over its store, which lists its family's size, and the store is held to the
// limit from that listing on.
func TestAStoreSaysWhatAGoldenHoldsWithNoVMMRunning(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}

	s := newStack(t, workspaceStackOpts(host, gate)...)
	stop := s.run(t)
	defer stop()

	golden := buildGolden(t, s)
	if golden.DiskBytes != 0 {
		t.Fatalf("a golden whose capture read nothing has its disk at %d", golden.DiskBytes)
	}

	const size = int64(8) << 30

	host.SetFamilyBytes(size)

	waitUntil(t, "the plane's pass over the store to record the golden's disk", func() bool {
		g, err := s.alloc.Golden(t.Context(), golden.ID)

		return err == nil && g.DiskBytes == size
	})

	charges, err := s.alloc.WorkspaceStorageCharges(t.Context())
	if err != nil || charges.GoldensCharged != size || len(charges.UnenforcedStores) != 0 {
		t.Errorf("once listed the goldens are charged %d with stores not yet held %+v (%v), want %d and none",
			charges.GoldensCharged, charges.UnenforcedStores, err, size)
	}
}
