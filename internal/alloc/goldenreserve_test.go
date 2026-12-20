package alloc

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// reserveRequest is a repository golden's build of wsImage.
func reserveRequest() GoldenBuildRequest {
	return GoldenBuildRequest{Scope: "acme/test", RepositoryID: 7777, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB,
		RequestedBy: "test"}
}

// A BUILD FROM BEFORE STAGE 4C, OR PLACED ON A NODE BELOW THE WIRE THAT HOLDS ITS ROOT, RESERVES NOTHING (#516
// stage 4c): a ledger written before migration 180 holds every building golden so, and a build on an older node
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

	// PUBLISHED, ITS READ DISK ALONE: the reservation was a ceiling on what its root could hold.
	b, err := a.WorkspaceCompute(ctx, g.BuilderCompute)
	if err != nil {
		t.Fatal(err)
	}

	launching, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, wsHolder)
	if err != nil {
		t.Fatal(err)
	}

	running, err := a.MarkComputeRunning(ctx, b.ID, launching)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.RecordGoldenEvidence(ctx, b.ID, running, wsHolder, wsDeployment, evidenceFor(g, b.ID)); err != nil {
		t.Fatal(err)
	}

	if err := a.MarkComputeGone(ctx, b.ID, running, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatal(err)
	}

	if err := a.PublishGolden(ctx, g.ID); err != nil {
		t.Fatalf("PublishGolden: %v", err)
	}

	if charged, _ := goldenCharges(t, a); charged != 8<<30+6<<30 {
		t.Errorf("published with its disk read at 6 GiB the build is charged %d all told, want its disk alone",
			charged-8<<30)
	}
}

// A BUILD FAILED WHILE ITS BUILDER IS STILL PLACED, NEVER HANDED TO A NODE, OWES NOTHING (#516 stage 4c): its
// builder is refused and its golden failed in one transaction, and the reservation it took ends with them; one
// no longer placed is refused, for its caller to fail it the conservative way.
func TestAPlacedBuildFailedOwesNothing(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)

	readDisk(t, a, publishedGolden(t, a, epoch))
	listStore(t, a, listingHostAt(t, a, GoldenRootHoldWireVersion), nil, nil)
	a.storage = StorageLimits{Deployment: int64(config.TiB)}

	g, b, err := a.RequestGoldenBuild(ctx, reserveRequest())
	if err != nil || g.ReservedBytes != 8<<30 {
		t.Fatalf("RequestGoldenBuild reserved %d (%v), want 8 GiB", g.ReservedBytes, err)
	}

	if err := a.FailPlacedGoldenBuild(ctx, b.ID, b.Epoch-1, "test"); !errors.Is(err, ErrFenced) {
		t.Fatalf("a failure at a stale epoch answered %v, want it fenced", err)
	}

	if err := a.FailPlacedGoldenBuild(ctx, b.ID, b.Epoch, "below its wire"); err != nil {
		t.Fatalf("FailPlacedGoldenBuild: %v", err)
	}

	got, err := a.Golden(ctx, g.ID)
	if err != nil || got.State != workspace.GoldenFailed || got.Detail != "below its wire" {
		t.Fatalf("the golden is %s with %q (%v), want failed saying why", got.State, got.Detail, err)
	}

	if builder, err := a.WorkspaceCompute(ctx, b.ID); err != nil || builder.Phase != workspace.PhaseRefused {
		t.Fatalf("its builder is %s (%v), want refused", builder.Phase, err)
	}

	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Errorf("the goldens are charged %d, want the earlier golden's 8 GiB alone", charged)
	}

	// CANCELLED MEANWHILE, its builder still placed: it keeps its own detail, and owes nothing either.
	cancelled, cancelledBuilder, err := a.RequestGoldenBuild(ctx, reserveRequest())
	if err != nil {
		t.Fatal(err)
	}

	if err := a.FailGolden(ctx, cancelled.ID, workspace.GoldenBuilding, "cancelled"); err != nil {
		t.Fatal(err)
	}

	if charged, _ := goldenCharges(t, a); charged != 2*8<<30 {
		t.Fatalf("a cancelled build owing its family's proof is charged %d all told, want its reservation too", charged)
	}

	if err := a.FailPlacedGoldenBuild(ctx, cancelledBuilder.ID, cancelledBuilder.Epoch, "below its wire"); err != nil {
		t.Fatalf("FailPlacedGoldenBuild of a cancelled build: %v", err)
	}

	if got, err := a.Golden(ctx, cancelled.ID); err != nil || got.State != workspace.GoldenFailed ||
		got.Detail != "cancelled" {
		t.Fatalf("the cancelled golden is %s with %q (%v), want failed, its detail kept", got.State, got.Detail, err)
	}

	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Errorf("a cancelled build never handed to a node is still charged %d all told, want nothing of it", charged)
	}

	// LAUNCHING, IT MAY HAVE STARTED: refused here.
	_, launching, launchingEpoch := launchedBuild(t, a, wsHolder)
	if err := a.FailPlacedGoldenBuild(ctx, launching, launchingEpoch, "test"); !errors.Is(err, ErrBadTransition) {
		t.Errorf("a launching build's failure here answered %v, want it refused", err)
	}
}

// A BUILD'S REQUESTED DISK IS RESERVED AS ITS STORE PROVISIONS IT, ROUNDED UP TO A WHOLE MiB (#516 stage 4c), so a
// node holding it to that reservation never refuses the root its store would make.
func TestARequestedDiskIsReservedInWholeMiB(t *testing.T) {
	t.Parallel()

	a, _ := newWorkspaceAllocator(t, WithStorageLimits(StorageLimits{Deployment: int64(config.TiB)}))

	req := reserveRequest()
	req.Disk = 8*config.GiB + 512

	var (
		reserved int64
		held     bool
	)

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		var err error

		reserved, held, err = a.admitGoldenBuildTx(t.Context(), tx, &req,
			workspaceCaps{store: wsStore, wire: GoldenRootHoldWireVersion})

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if !held || reserved != 8<<30+1<<20 {
		t.Errorf("a disk a sector past 8 GiB reserved %d (held %t), want 8 GiB and a MiB, held", reserved, held)
	}
}

// launchedBuild asks a build of reserveRequest's and marks its builder launching by incarnation, answering the
// golden, its builder and the builder's epoch.
func launchedBuild(t *testing.T, a *Allocator, incarnation string) (workspace.Golden, string, int64) {
	t.Helper()

	return launchedBuildOf(t, a, incarnation, reserveRequest())
}

// launchedBuildOf is launchedBuild of req.
func launchedBuildOf(t *testing.T, a *Allocator, incarnation string, req GoldenBuildRequest) (workspace.Golden,
	string, int64,
) {
	t.Helper()

	g, c, err := a.RequestGoldenBuild(t.Context(), req)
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

	const over = "root_over_reservation"

	// HANDED TO ANOTHER PROCESS: the golden fails and the builder is refused, and nothing is recorded.
	first, firstBuilder, firstEpoch := launchedBuild(t, a, "another-process")
	if !first.RootHeld || first.ReservedBytes != 0 {
		t.Fatalf("a build of an image nothing says the size of reserved %d (held %t), want nothing, held",
			first.ReservedBytes, first.RootHeld)
	}

	recorded, err := a.RefuseGoldenBuildForRoot(ctx, firstBuilder, firstEpoch, over, refusal, "test")
	if err != nil || recorded {
		t.Fatalf("a refusal from another process answered %t, %v; want the golden failed, nothing recorded",
			recorded, err)
	}

	got, err := a.Golden(ctx, first.ID)
	if err != nil || got.State != workspace.GoldenFailed || got.RefusedRootBytes != 12<<30 ||
		got.RefusedReason != over || !strings.HasPrefix(got.Detail, "test; ask for it again with billet workspaces") ||
		strings.Contains(got.Detail, "reserves what its node said") {
		t.Fatalf("the refused golden is %s, refused for %q at %d with %q (%v), want failed at 12 GiB with its detail "+
			"and command, promising no reservation nothing recorded", got.State, got.RefusedReason,
			got.RefusedRootBytes, got.Detail, err)
	}

	if b, err := a.WorkspaceCompute(ctx, firstBuilder); err != nil || b.Phase != workspace.PhaseRefused {
		t.Fatalf("the refused build's builder is %s (%v), want refused", b.Phase, err)
	}

	// NAMED FOR BILLET CHECK, its size not learned.
	if refused, err := a.GoldensRefusedForRoot(ctx); err != nil || len(refused) != 1 || refused[0].ID != first.ID ||
		refused[0].Learned {
		t.Fatalf("the goldens refused for their root are %+v (%v), want the first, its size not learned", refused, err)
	}

	if charged, _ := goldenCharges(t, a); charged != 0 {
		t.Errorf("a build refused before anything was cloned is charged %d, want nothing", charged)
	}

	next, nextBuilder, nextEpoch := launchedBuild(t, a, wsHolder)
	if next.ReservedBytes != 0 {
		t.Fatalf("after a refusal from another process the next build reserved %d, want nothing", next.ReservedBytes)
	}

	// AT A STALE EPOCH: fenced, and nothing changes.
	if _, err := a.RefuseGoldenBuildForRoot(ctx, nextBuilder, nextEpoch-1, over, refusal, "test"); !errors.Is(err,
		ErrFenced) {
		t.Fatalf("a refusal at a stale epoch answered %v, want it fenced", err)
	}

	// FROM ITS OWN PROCESS: recorded, and the build after it reserves it.
	if recorded, err := a.RefuseGoldenBuildForRoot(ctx, nextBuilder, nextEpoch, over, refusal, "test"); err != nil ||
		!recorded {
		t.Fatalf("a refusal from its own process answered %t, %v; want it recorded", recorded, err)
	}

	if got, err := a.Golden(ctx, next.ID); err != nil || !strings.Contains(got.Detail,
		"the next build of its image reserves what its node said") {
		t.Fatalf("a refusal whose size was recorded says %q (%v), want it to say the next build reserves it",
			got.Detail, err)
	}

	refused, err := a.GoldensRefusedForRoot(ctx)
	if err != nil || len(refused) != 1 || refused[0].ID != next.ID || refused[0].Needed != 12<<30 ||
		!refused[0].Learned || refused[0].Reason != over ||
		refused[0].Command != "billet workspaces goldens build --scope acme/test --image "+wsImage+
			" --vcpu 2 --memory 4GiB --plain (for repository id 7777, which that name must still name)"+
			goldenBuildCommandCaveat ||
		!strings.Contains(refused[0].Command, "--package-managers") {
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
	if _, err := a.RefuseGoldenBuildForRoot(ctx, thirdBuilder, thirdEpoch, "store_mismatch", RootRefusal{}, "test"); err != nil {
		t.Fatalf("RefuseGoldenBuildForRoot: %v", err)
	}

	if charged, _ := goldenCharges(t, a); charged != 0 {
		t.Errorf("a refused build that reserved 12 GiB is still charged %d, want nothing", charged)
	}

	// THE GENERATION IT RESOLVED FINDS IT TOO, asked for by name, and a pinned generation's refusal erases nothing
	// the alias learned.
	byGeneration := reserveRequest()
	byGeneration.Image = refusal.Generation

	pinned, pinnedBuilder, pinnedEpoch := launchedBuildOf(t, a, wsHolder, byGeneration)
	if pinned.ReservedBytes != 12<<30 {
		t.Fatalf("a build of the generation an alias resolved to reserved %d, want the 12 GiB said of it",
			pinned.ReservedBytes)
	}

	if _, err := a.RefuseGoldenBuildForRoot(ctx, pinnedBuilder, pinnedEpoch, over,
		RootRefusal{Generation: refusal.Generation, Bytes: 10 << 30}, "test"); err != nil {
		t.Fatalf("RefuseGoldenBuildForRoot: %v", err)
	}

	again, againBuilder, againEpoch := launchedBuild(t, a, wsHolder)
	if again.ReservedBytes != 12<<30 {
		t.Errorf("after its generation's own refusal a build of the alias reserved %d, want the 12 GiB still",
			again.ReservedBytes)
	}

	// A SMALLER SIZE SAID AGAIN OF THE SAME GENERATION AND IMAGE LEAVES THE LARGER STANDING.
	if _, err := a.RefuseGoldenBuildForRoot(ctx, againBuilder, againEpoch, over,
		RootRefusal{Generation: refusal.Generation, Bytes: 6 << 30}, "test"); err != nil {
		t.Fatalf("RefuseGoldenBuildForRoot: %v", err)
	}

	if after, _, _ := launchedBuild(t, a, wsHolder); after.ReservedBytes != 12<<30 {
		t.Errorf("after a smaller size was said again a build of the alias reserved %d, want 12 GiB",
			after.ReservedBytes)
	}

	// AND A REASON OUTSIDE THE WIRE'S CLOSED WORDS IS NONE.
	_, builder, epoch := launchedBuild(t, a, wsHolder)
	if _, err := a.RefuseGoldenBuildForRoot(ctx, builder, epoch, "root_unmeasured", RootRefusal{},
		"test"); err == nil || !strings.Contains(err.Error(), "no reason a build's root is refused for") {
		t.Errorf("a refusal for a root not measured answered %v, want it refused as no reason", err)
	}
}

// A BUILD'S RESERVATION COUNTS BEFORE ITS STORE IS FIRST LISTED, AND WHILE ITS DISK IS UNREAD ONCE IT IS
// PUBLISHED (#516 stage 4c): each is the most its root was let hold, so two builds on a store no listing read yet
// never both pass the limit, and a golden published with its disk unread is charged its reservation, never
// nothing.
func TestAReservationCountsBeforeAListingAndWhileItsDiskIsUnread(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)

	// A GOLDEN OF THE IMAGE, ITS DISK READ AT 8 GIB, on a store no host at the wire listed yet.
	readDisk(t, a, publishedGolden(t, a, epoch))
	holding := listingHostAt(t, a, GoldenRootHoldWireVersion)

	a.storage = StorageLimits{Deployment: 12 << 30}

	first, firstBuilder, firstEpoch := launchedBuild(t, a, wsHolder)
	if first.ReservedBytes != 8<<30 {
		t.Fatalf("the first build reserved %d, want 8 GiB", first.ReservedBytes)
	}

	if _, _, err := a.RequestGoldenBuild(ctx, reserveRequest()); !errors.Is(err, ErrStorageCap) {
		t.Fatalf("a second 8 GiB build under a 12 GiB limit before its store's first listing answered %v, want a "+
			"refusal for storage", err)
	}

	// PUBLISHED WITH ITS DISK UNREAD, as a limit set since lets it be: charged its reservation.
	listStore(t, a, holding, nil, nil)

	running, err := a.MarkComputeRunning(ctx, firstBuilder, firstEpoch)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.RecordGoldenEvidence(ctx, firstBuilder, running, wsHolder, wsDeployment,
		evidenceFor(first, firstBuilder)); err != nil {
		t.Fatal(err)
	}

	if err := a.MarkComputeGone(ctx, firstBuilder, running, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatal(err)
	}

	a.storage = StorageLimits{}

	if err := a.PublishGolden(ctx, first.ID); err != nil {
		t.Fatalf("PublishGolden: %v", err)
	}

	if got, err := a.Golden(ctx, first.ID); err != nil || got.State != workspace.GoldenPublished || got.DiskBytes != 0 {
		t.Fatalf("the golden is %s with its disk at %d (%v), want published unread", got.State, got.DiskBytes, err)
	}

	if charged, unknown := goldenCharges(t, a); charged != 16<<30 || unknown != 0 {
		t.Errorf("with a golden published unread the goldens are charged %d (%d unknown), want both 8 GiB, its "+
			"reservation among them", charged, unknown)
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
		if _, err := a.RefuseGoldenBuildForRoot(ctx, builder, epoch, "root_over_reservation", bad, "test"); err == nil {
			t.Errorf("a refusal %+v was taken", bad)
		}
	}

	if got, err := a.Golden(ctx, g.ID); err != nil || got.State != workspace.GoldenBuilding {
		t.Errorf("after refusals that said nothing the build is %s (%v), want still building", got.State, err)
	}
}

// A REFUSED GOLDEN IS FOLLOWED BY A LATER BUILD OF ITS REPOSITORY, BY GITHUB'S ID, WHATEVER ITS NAME (#516 stage
// 4c): a rename's build follows it, and another repository taking its old name does not.
func TestARefusedGoldenIsFollowedByItsRepositorysNextBuild(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t, WithStorageLimits(StorageLimits{Deployment: int64(config.TiB)}))

	listStore(t, a, listingHostAt(t, a, GoldenRootHoldWireVersion), nil, nil)

	g, builder, epoch := launchedBuild(t, a, wsHolder)
	if _, err := a.RefuseGoldenBuildForRoot(ctx, builder, epoch, "store_mismatch", RootRefusal{}, "test"); err != nil {
		t.Fatal(err)
	}

	named := func() []string {
		t.Helper()

		refused, err := a.GoldensRefusedForRoot(ctx)
		if err != nil {
			t.Fatal(err)
		}

		var ids []string
		for i := range refused {
			ids = append(ids, refused[i].ID)
		}

		return ids
	}

	// ANOTHER REPOSITORY UNDER ITS OLD NAME follows nothing of it.
	other := reserveRequest()
	other.RepositoryID = 8888

	if _, _, err := a.RequestGoldenBuild(ctx, other); err != nil {
		t.Fatal(err)
	}

	if ids := named(); len(ids) != 1 || ids[0] != g.ID {
		t.Fatalf("after another repository's build under its name the refused goldens are %v, want %s", ids, g.ID)
	}

	// ITS OWN, RENAMED, follows it.
	renamed := reserveRequest()
	renamed.Scope = "acme/renamed"

	if _, _, err := a.RequestGoldenBuild(ctx, renamed); err != nil {
		t.Fatal(err)
	}

	if ids := named(); len(ids) != 0 {
		t.Errorf("after its repository's build under a new name the refused goldens are %v, want none", ids)
	}
}

// A SIZE SAID AGAIN SMALLER KEEPS THE LARGER, WITH THE NODE AND TIME THAT SAID IT (#516 stage 4c); a larger takes
// all three.
func TestARootSizeKeepsWhoSaidItsLargest(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t, WithStorageLimits(StorageLimits{Deployment: int64(config.TiB)}))

	listStore(t, a, listingHostAt(t, a, GoldenRootHoldWireVersion), nil, nil)

	const generation = wsImage + "-resolved"

	at := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	say := func(when time.Time, bytes int64) {
		t.Helper()

		a.now = func() time.Time { return when }

		_, builder, epoch := launchedBuild(t, a, wsHolder)
		if _, err := a.RefuseGoldenBuildForRoot(ctx, builder, epoch, "root_over_reservation",
			RootRefusal{Generation: generation, Bytes: bytes}, "test"); err != nil {
			t.Fatal(err)
		}
	}

	recorded := func() (int64, string) {
		t.Helper()

		var (
			bytes int64
			when  string
		)

		if err := a.db.Reader().QueryRowContext(ctx, `SELECT bytes, recorded_at FROM golden_root_sizes
			 WHERE store_id = $1 AND generation = $2 AND image = $3`, wsStore, generation, wsImage).Scan(&bytes,
			&when); err != nil {
			t.Fatal(err)
		}

		return bytes, when
	}

	say(at, 12<<30)

	_, first := recorded()

	say(at.Add(time.Hour), 6<<30)

	if bytes, when := recorded(); bytes != 12<<30 || when != first {
		t.Errorf("after a smaller size the record is %d at %s, want 12 GiB at %s", bytes, when, first)
	}

	say(at.Add(2*time.Hour), 16<<30)

	if bytes, when := recorded(); bytes != 16<<30 || when == first {
		t.Errorf("after a larger size the record is %d at %s, want 16 GiB at its own time", bytes, when)
	}
}

// A BUILD CANCELLED BEFORE ITS BUILDER IS REFUSED OWES NOTHING ONCE IT IS (#516 stage 4c), in either order its
// end reaches the ledger: a placed builder stopped after its golden was cancelled, and a root refusal arriving
// after the cancellation. Each builder proved it started nothing, so its reservation ends with it.
func TestACancelledBuildsReservationEndsWithItsRefusedBuilder(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)

	readDisk(t, a, publishedGolden(t, a, epoch))
	listStore(t, a, listingHostAt(t, a, GoldenRootHoldWireVersion), nil, nil)
	a.storage = StorageLimits{Deployment: int64(config.TiB)}

	// STOPPED PLACED AFTER ITS CANCELLATION, as the reconcile pass stops what nothing waits for.
	placed, placedBuilder, err := a.RequestGoldenBuild(ctx, reserveRequest())
	if err != nil || placed.ReservedBytes != 8<<30 {
		t.Fatalf("RequestGoldenBuild reserved %d (%v), want 8 GiB", placed.ReservedBytes, err)
	}

	if err := a.FailGolden(ctx, placed.ID, workspace.GoldenBuilding, "cancelled"); err != nil {
		t.Fatal(err)
	}

	if err := a.MarkComputeRefused(ctx, placedBuilder.ID, placedBuilder.Epoch, "stopped", false); err != nil {
		t.Fatalf("MarkComputeRefused: %v", err)
	}

	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Errorf("a cancelled build whose placed builder was stopped is charged %d all told, want nothing of it",
			charged-8<<30)
	}

	// ITS ROOT REFUSED AFTER ITS CANCELLATION.
	launched, builder, builderEpoch := launchedBuild(t, a, wsHolder)
	if err := a.FailGolden(ctx, launched.ID, workspace.GoldenBuilding, "cancelled"); err != nil {
		t.Fatal(err)
	}

	if _, err := a.RefuseGoldenBuildForRoot(ctx, builder, builderEpoch, "root_over_reservation",
		RootRefusal{Generation: wsImage, Bytes: 12 << 30}, "test"); err != nil {
		t.Fatalf("RefuseGoldenBuildForRoot: %v", err)
	}

	if got, err := a.Golden(ctx, launched.ID); err != nil || got.Detail != "cancelled" {
		t.Fatalf("the cancelled golden says %q (%v), want its cancellation kept", got.Detail, err)
	}

	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Errorf("a cancelled build whose root was refused is charged %d all told, want nothing of it",
			charged-8<<30)
	}
}

// A BUILDER REFUSED WHILE ITS GOLDEN STILL BUILDS FAILS IT OWING NOTHING (#516 stage 4c): its end fails the golden
// and, refused, settles its family in the same transaction, so its reservation ends with it.
func TestABuilderRefusedWhileItsGoldenBuildsLeavesItOwingNothing(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)

	readDisk(t, a, publishedGolden(t, a, epoch))
	listStore(t, a, listingHostAt(t, a, GoldenRootHoldWireVersion), nil, nil)
	a.storage = StorageLimits{Deployment: int64(config.TiB)}

	g, b, err := a.RequestGoldenBuild(ctx, reserveRequest())
	if err != nil || g.ReservedBytes != 8<<30 {
		t.Fatalf("RequestGoldenBuild reserved %d (%v), want 8 GiB", g.ReservedBytes, err)
	}

	if err := a.MarkComputeRefused(ctx, b.ID, b.Epoch, "nothing started", false); err != nil {
		t.Fatalf("MarkComputeRefused: %v", err)
	}

	if got, err := a.Golden(ctx, g.ID); err != nil || got.State != workspace.GoldenFailed {
		t.Fatalf("the golden is %s (%v), want failed by its builder's end", got.State, err)
	}

	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Errorf("a build whose builder was refused is charged %d all told, want nothing of it", charged-8<<30)
	}
}
