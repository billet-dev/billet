package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// reserveRequest is a repository golden's build of wsImage.
func reserveRequest() GoldenBuildRequest {
	return GoldenBuildRequest{Scope: "acme/test", RepositoryID: 7777, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB,
		RequestedBy: "test"}
}

// A BUILD FROM BEFORE STAGE 4C, OR PLACED ON A NODE BELOW THE WIRE THAT HOLDS ITS ROOT, RESERVES NOTHING (#516
// stage 4c): a ledger written before migration 179 holds every building golden so, and a build on an older node
// is placed whatever the limit, charged only once its disk is read, as before; the upgrade refuses nothing.
func TestABuildBelowTheWireThatHoldsItsRootReservesNothing(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	// A LIMIT NO GOLDEN COULD FIT, on a host at the wire that lists its store but does not hold a build's root.
	a, _ := newWorkspaceAllocator(t, WithStorageLimits(StorageLimits{Deployment: int64(config.GiB)}))
	listStore(t, a, listingHostAt(t, a, GoldenListingProofWireVersion), nil, nil)

	g, _, err := a.RequestGoldenBuild(ctx, reserveRequest())
	if err != nil {
		t.Fatalf("a build on a node below the wire that holds its root was refused: %v", err)
	}

	if g.RootHeld || g.ReservedBytes != 0 {
		t.Fatalf("a build on a node below the wire reserved %d (held %t), want nothing", g.ReservedBytes, g.RootHeld)
	}

	if got, err := a.Golden(ctx, g.ID); err != nil || got.RootHeld || got.ReservedBytes != 0 {
		t.Fatalf("the ledger holds the build reserving %d (held %t, %v), want nothing", got.ReservedBytes,
			got.RootHeld, err)
	}

	if charged, unknown := goldenCharges(t, a); charged != 0 || unknown != 0 {
		t.Fatalf("a build that reserved nothing is charged %d (%d unknown), want nothing until its disk is read",
			charged, unknown)
	}

	charges, err := a.WorkspaceStorageCharges(ctx)
	if err != nil || len(charges.UnheldNodes) != 1 || !strings.HasPrefix(charges.UnheldNodes[0], wsHost+" ") {
		t.Fatalf("the nodes holding no build's root are %v (%v), want %s", charges.UnheldNodes, err, wsHost)
	}

	if err := a.RecordGoldenDiskBytes(ctx, g.ID, 8<<30); err != nil {
		t.Fatalf("RecordGoldenDiskBytes: %v", err)
	}

	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Errorf("once its disk is read the build is charged %d, want 8 GiB", charged)
	}
}

// A BUILD ON A NODE THAT HOLDS ITS ROOT RESERVES WHAT ITS IMAGE IS KNOWN TO NEED, ADMITTED AGAINST THE
// DEPLOYMENT'S LIMIT BEFORE ANYTHING IS WRITTEN (#516 stage 4c): the largest disk read of a golden of its image in
// its store; charged that until it is published, and its disk alone after; refused for storage, recording
// nothing, where it does not fit.
func TestABuildOnANodeThatHoldsItsRootReservesItsImagesDisk(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)

	// A GOLDEN OF THE SAME IMAGE, ITS DISK READ AT 8 GIB.
	readDisk(t, a, publishedGolden(t, a, epoch))

	holding := listingHostAt(t, a, GoldenRootHoldWireVersion)
	listStore(t, a, holding, nil, nil)

	// ROOM FOR THE EARLIER GOLDEN'S DISK AND NOT FOR A SECOND.
	a.storage = StorageLimits{Deployment: 8<<30 + 8<<30 - 1}

	before, err := a.UnsettledGoldens(ctx)
	if err != nil {
		t.Fatalf("UnsettledGoldens: %v", err)
	}

	if _, _, err := a.RequestGoldenBuild(ctx, reserveRequest()); !errors.Is(err, ErrStorageCap) ||
		!strings.Contains(err.Error(), "8GiB") {
		t.Fatalf("a build the limit has no room for answered %v, want a storage refusal naming its 8 GiB", err)
	}

	if after, err := a.UnsettledGoldens(ctx); err != nil || len(after) != len(before) {
		t.Fatalf("a refused build recorded something: %d unsettled goldens (%v), want %d", len(after), err,
			len(before))
	}

	a.storage = StorageLimits{Deployment: 2 * 8 << 30}

	g, _, err := a.RequestGoldenBuild(ctx, reserveRequest())
	if err != nil {
		t.Fatalf("a build the limit has room for was refused: %v", err)
	}

	if !g.RootHeld || g.ReservedBytes != 8<<30 {
		t.Fatalf("the build reserved %d (held %t), want the earlier golden's 8 GiB, held", g.ReservedBytes, g.RootHeld)
	}

	if charged, _ := goldenCharges(t, a); charged != 2*8<<30 {
		t.Errorf("with the build placed the goldens are charged %d, want both 8 GiB disks", charged)
	}

	// A DISK READ BELOW WHAT IT RESERVED: the reservation holds while it builds.
	if err := a.RecordGoldenDiskBytes(ctx, g.ID, 6<<30); err != nil {
		t.Fatalf("RecordGoldenDiskBytes: %v", err)
	}

	if charged, _ := goldenCharges(t, a); charged != 2*8<<30 {
		t.Errorf("a build whose disk read below its reservation is charged %d all told, want its reservation", charged)
	}
}

// launchedBuild asks a build of reserveRequest's and marks its builder launching by incarnation, answering the
// golden, its builder and the builder's epoch.
func launchedBuild(t *testing.T, a *Allocator, incarnation string) (workspace.Golden, string, int64) {
	t.Helper()

	g, c, err := a.RequestGoldenBuild(t.Context(), reserveRequest())
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	epoch, err := a.MarkComputeLaunching(t.Context(), c.ID, c.Epoch, incarnation)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	return g, c.ID, epoch
}

// A ROOT A BUILD'S NODE REFUSED FAILS ITS GOLDEN AND REFUSES ITS BUILDER IN ONE TRANSACTION, AND ITS SIZE IS
// RECORDED ONLY FROM THE PROCESS THE BUILD WAS HANDED TO, BY THE GENERATION IT RESOLVED; THE NEXT BUILD OF THE
// IMAGE RESERVES IT (#516 stage 4c). The golden owes nothing, its node having proved nothing started, and is
// named for billet check, with the command that asks for it again, until a later build of its scope and shape
// follows it.
func TestARootRefusalIsRecordedOnlyFromItsBuildsProcess(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t, WithStorageLimits(StorageLimits{Deployment: int64(config.TiB)}))

	listStore(t, a, listingHostAt(t, a, GoldenRootHoldWireVersion), nil, nil)

	refusal := RootRefusal{Generation: wsImage + "-resolved", Bytes: 12 << 30}

	// HANDED TO ANOTHER PROCESS: the golden fails and the builder is refused, and nothing is recorded.
	first, firstBuilder, firstEpoch := launchedBuild(t, a, "another-process")
	if !first.RootHeld || first.ReservedBytes != 0 {
		t.Fatalf("a build of an image nothing says the size of reserved %d (held %t), want nothing, held",
			first.ReservedBytes, first.RootHeld)
	}

	recorded, err := a.RefuseGoldenBuildForRoot(ctx, firstBuilder, firstEpoch, refusal, "test")
	if err != nil || recorded {
		t.Fatalf("a refusal from another process answered %t, %v; want the golden failed, nothing recorded",
			recorded, err)
	}

	got, err := a.Golden(ctx, first.ID)
	if err != nil || got.State != workspace.GoldenFailed || got.RefusedRootBytes != 12<<30 || got.Detail != "test" {
		t.Fatalf("the refused golden is %s, refused at %d with %q (%v), want failed at 12 GiB with its detail",
			got.State, got.RefusedRootBytes, got.Detail, err)
	}

	if b, err := a.WorkspaceCompute(ctx, firstBuilder); err != nil || b.Phase != workspace.PhaseRefused {
		t.Fatalf("the refused build's builder is %s (%v), want refused", b.Phase, err)
	}

	if charged, _ := goldenCharges(t, a); charged != 0 {
		t.Errorf("a build refused before anything was cloned is charged %d, want nothing", charged)
	}

	next, nextBuilder, nextEpoch := launchedBuild(t, a, wsHolder)
	if next.ReservedBytes != 0 {
		t.Fatalf("after a refusal from another process the next build reserved %d, want nothing", next.ReservedBytes)
	}

	// AT A STALE EPOCH: fenced, and nothing changes.
	if _, err := a.RefuseGoldenBuildForRoot(ctx, nextBuilder, nextEpoch-1, refusal, "test"); !errors.Is(err,
		ErrFenced) {
		t.Fatalf("a refusal at a stale epoch answered %v, want it fenced", err)
	}

	// FROM ITS OWN PROCESS: recorded, and the build after it reserves it.
	if recorded, err := a.RefuseGoldenBuildForRoot(ctx, nextBuilder, nextEpoch, refusal, "test"); err != nil ||
		!recorded {
		t.Fatalf("a refusal from its own process answered %t, %v; want it recorded", recorded, err)
	}

	refused, err := a.GoldensRefusedForRoot(ctx)
	if err != nil || len(refused) != 1 || refused[0].ID != next.ID || refused[0].Needed != 12<<30 ||
		refused[0].Command != "billet workspaces goldens build --scope acme/test --image "+wsImage+
			" --vcpu 2 --memory 4GiB --plain" {
		t.Fatalf("the goldens refused for their root are %+v (%v), want the latest, needing 12 GiB, with its "+
			"command", refused, err)
	}

	third, thirdBuilder, thirdEpoch := launchedBuild(t, a, wsHolder)
	if third.ReservedBytes != 12<<30 {
		t.Fatalf("after a recorded refusal the next build reserved %d, want 12 GiB", third.ReservedBytes)
	}

	if refused, err := a.GoldensRefusedForRoot(ctx); err != nil || len(refused) != 0 {
		t.Errorf("once a later build followed, the goldens refused for their root are %+v (%v), want none", refused,
			err)
	}

	if charged, _ := goldenCharges(t, a); charged != 12<<30 {
		t.Fatalf("a build reserving 12 GiB is charged %d, want 12 GiB", charged)
	}

	// A REFUSAL OF A BUILD THAT RESERVED SOMETHING ENDS ITS CHARGE: nothing was cloned, so it owes nothing.
	if _, err := a.RefuseGoldenBuildForRoot(ctx, thirdBuilder, thirdEpoch, RootRefusal{}, "test"); err != nil {
		t.Fatalf("RefuseGoldenBuildForRoot: %v", err)
	}

	if charged, _ := goldenCharges(t, a); charged != 0 {
		t.Errorf("a refused build that reserved 12 GiB is still charged %d, want nothing", charged)
	}
}

// A REFUSAL THAT SAYS NO SIZE IS NONE, and refuses nothing (#516 stage 4c).
func TestARootRefusalSayingNoSizeIsNone(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t, WithStorageLimits(StorageLimits{Deployment: int64(config.TiB)}))

	listStore(t, a, listingHostAt(t, a, GoldenRootHoldWireVersion), nil, nil)

	g, builder, epoch := launchedBuild(t, a, wsHolder)

	for _, bad := range []RootRefusal{
		{Generation: "", Bytes: 1 << 30}, {Generation: "g", Bytes: -1}, {Generation: "g", Bytes: 1000},
	} {
		if _, err := a.RefuseGoldenBuildForRoot(ctx, builder, epoch, bad, "test"); err == nil {
			t.Errorf("a refusal %+v was taken", bad)
		}
	}

	if got, err := a.Golden(ctx, g.ID); err != nil || got.State != workspace.GoldenBuilding {
		t.Errorf("after refusals that said nothing the build is %s (%v), want still building", got.State, err)
	}
}
