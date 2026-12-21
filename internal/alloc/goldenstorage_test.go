package alloc

import (
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// goldenCharges is what the deployment's limit sums of goldens now, and how many of them it holds to it as
// sizes it cannot tell.
func goldenCharges(t *testing.T, a *Allocator) (int64, int64) {
	t.Helper()

	charges, err := a.WorkspaceStorageCharges(t.Context())
	if err != nil {
		t.Fatalf("WorkspaceStorageCharges: %v", err)
	}

	return charges.GoldensCharged, charges.GoldensUnknown
}

// unenforced is the stores WorkspaceStorageCharges says hold goldens not yet held to the limit.
func unenforced(t *testing.T, a *Allocator) []UnenforcedStore {
	t.Helper()

	charges, err := a.WorkspaceStorageCharges(t.Context())
	if err != nil {
		t.Fatalf("WorkspaceStorageCharges: %v", err)
	}

	return charges.UnenforcedStores
}

// listingHost registers wsHost again at GoldenListingProofWireVersion, creating checkouts at 32 GiB, as the
// process wsHolder with its fingerprint recorded, and answers its epoch.
func listingHost(t *testing.T, a *Allocator) int64 {
	t.Helper()

	return listingHostAt(t, a, GoldenListingProofWireVersion)
}

// listingHostAt is listingHost at wire.
func listingHostAt(t *testing.T, a *Allocator, wire int) int64 {
	t.Helper()

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.Incarnation = wsHolder
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = wire, wire
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces, reg.WorkspaceVolumeBytes = true, 32<<30

	epoch, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if err := a.RecordNodeFingerprint(t.Context(), wsHost, epoch, wsImage, wsFingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}

	return epoch
}

// listStore records wsHost's registration epoch listing wsStore, unread being the goldens it should have
// read, saying sizes, and fails t unless it was recorded.
func listStore(t *testing.T, a *Allocator, epoch int64, unread []string, sizes map[string]int64) {
	t.Helper()

	recorded, err := a.RecordStoreListing(t.Context(), wsHost, wsHolder, epoch, wsStore, time.Now(), unread, nil, nil,
		sizes)
	if err != nil || !recorded {
		t.Fatalf("RecordStoreListing: %t, %v", recorded, err)
	}
}

// unreadOf is what a listing of wsStore should read now, as UnreadGoldensOf reads it before one is asked.
func unreadOf(t *testing.T, a *Allocator) []string {
	t.Helper()

	ids, err := a.UnreadGoldensOf(t.Context(), wsStore)
	if err != nil {
		t.Fatalf("UnreadGoldensOf: %v", err)
	}

	return ids
}

// GOLDENS COUNT AGAINST THE DEPLOYMENT'S LIMIT AND NO OWNER'S, AND ONLY ONCE THEIR STORE IS LISTED (#516
// stage 4): a golden has no owner, so its disk is summed only into max_storage, beside every open workspace's
// disks; before a host of its store at the wire lists it, even a golden whose disk was read counts nothing,
// so a controller upgraded ahead of its nodes refuses no create it admitted before.
func TestGoldensFillTheDeploymentsLimitOnceTheirStoreIsListed(t *testing.T) {
	t.Parallel()

	const checkout = int64(32) << 30

	for _, tc := range []struct {
		name   string
		limits StorageLimits
		listed bool
		admit  bool
	}{
		// ONE GOLDEN, ITS DISK, AND A WORKSPACE OF IT: checkout + root, and the golden's own disk once listed.
		{"the deployment's limit before the store is listed", StorageLimits{Deployment: checkout + 8<<30}, false, true},
		{"the deployment's limit without room for the golden", StorageLimits{Deployment: checkout + 2*8<<30 - 1}, true,
			false},
		{"the deployment's limit with room", StorageLimits{Deployment: checkout + 2*8<<30}, true, true},
		{"an owner's limit, which counts no golden", StorageLimits{PerOwner: checkout + 8<<30}, true, true},
	} {
		a, epoch := limitedWorkspaceAllocator(t, tc.limits)
		g := readDisk(t, a, publishedGolden(t, a, epoch))

		epoch = listingHost(t, a)
		if tc.listed {
			listStore(t, a, epoch, nil, nil)
		}

		_, err := storageCreate(t, a, g, "one", "octocat", 583231)

		switch {
		case tc.admit && err != nil:
			t.Errorf("%s: a create that fits was refused: %v", tc.name, err)
		case !tc.admit && (!errors.Is(err, ErrStorageCap) || !strings.Contains(err.Error(), "the goldens' disks held to it")):
			t.Errorf("%s: a create the golden leaves no room for answered %v, want a storage refusal summing it",
				tc.name, err)
		}
	}
}

// A GOLDEN IS CHARGED ITS DISK AS ITS STORE'S LISTING READ IT, UNTIL ITS REMOVAL IS RECORDED (#516 stage 4),
// through its retirement and removal; a listing by a node that does not now build in the store at the wire,
// or of another registration, records nothing.
func TestAGoldenIsChargedUntilItsRemovalIsRecorded(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	family := map[string]int64{g.BuilderCompute: 20 << 30}

	// THE SAME PROCESS, ITS STORE, BELOW THE WIRE; then a registration that named no process.
	register := func(incarnation string, wire int) int64 {
		t.Helper()

		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.Incarnation = incarnation
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = wire, wire
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore

		e, err := a.RegisterNode(ctx, reg)
		if err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}

		return e
	}

	notRecorded := func(name, node, incarnation string, epoch int64, store string) {
		t.Helper()

		recorded, err := a.RecordStoreListing(ctx, node, incarnation, epoch, store, time.Now(), []string{g.ID}, nil, nil,
			family)
		if err != nil || recorded {
			t.Fatalf("a listing %s answered %t, %v; want nothing recorded", name, recorded, err)
		}

		if got, err := a.Golden(ctx, g.ID); err != nil || got.DiskBytes != 0 {
			t.Fatalf("a listing %s recorded the golden's disk at %d (%v)", name, got.DiskBytes, err)
		}

		if charged, unknown := goldenCharges(t, a); charged != 0 || unknown != 0 {
			t.Fatalf("a listing %s left the goldens charged %d (%d unknown), want nothing", name, charged, unknown)
		}
	}

	// EACH ITS NODE'S CURRENT REGISTRATION WHEN ASKED, so nothing but what it names refuses it.
	notRecorded("of a registration below the wire", wsHost, wsHolder, register(wsHolder, WorkspaceWireVersion), wsStore)
	notRecorded("of a registration that named no process", wsHost, "", register("", GoldenDisksWireVersion), wsStore)

	earlier := listingHost(t, a)
	epoch = listingHost(t, a)

	notRecorded("of another store than its node builds in", wsHost, wsHolder, epoch, "ceph:other/pool")
	notRecorded("of an earlier registration", wsHost, wsHolder, earlier, wsStore)
	notRecorded("of a later registration", wsHost, wsHolder, epoch+1, wsStore)
	notRecorded("by another process than its registration's", wsHost, "another-process", epoch, wsStore)
	notRecorded("by no process named", wsHost, "", epoch, wsStore)
	notRecorded("by a node never registered", "nobody", wsHolder, epoch, wsStore)

	for _, size := range []int64{0, -1, 1 << 51, 8<<30 + 1} {
		if _, err := a.RecordStoreListing(ctx, wsHost, wsHolder, epoch, wsStore, time.Now(), nil, nil, nil,
			map[string]int64{g.BuilderCompute: size}); err == nil {
			t.Errorf("a family's size of %d was recorded", size)
		}
	}

	listStore(t, a, epoch, []string{g.ID}, map[string]int64{g.BuilderCompute: 10 << 30})

	if charged, unknown := goldenCharges(t, a); charged != 10<<30 || unknown != 0 {
		t.Fatalf("a published golden whose store said 10 GiB is charged %d (%d unknown)", charged, unknown)
	}

	if err := a.RetireGolden(ctx, g.ID); err != nil {
		t.Fatalf("RetireGolden: %v", err)
	}

	if err := a.BeginGoldenRemoval(ctx, g.ID); err != nil {
		t.Fatalf("BeginGoldenRemoval: %v", err)
	}

	if charged, _ := goldenCharges(t, a); charged != 10<<30 {
		t.Fatalf("a golden being removed is charged %d, want its disk until its removal is recorded", charged)
	}

	if err := a.MarkGoldenCopy(ctx, g.ID, g.Node, workspace.CopyRemoved); err != nil {
		t.Fatalf("MarkGoldenCopy: %v", err)
	}

	if err := a.FinishGoldenRemoval(ctx, g.ID); err != nil {
		t.Fatalf("FinishGoldenRemoval: %v", err)
	}

	if charged, unknown := goldenCharges(t, a); charged != 0 || unknown != 0 {
		t.Errorf("a removed golden is charged %d (%d unknown), want nothing", charged, unknown)
	}
}

// A GOLDEN STILL BUILDING IS CHARGED ONLY ONCE ITS DISK IS READ, AND A FAILED ONE UNTIL ITS FAMILY'S RECLAIM
// IS PROVED (#516 stages 4 and 4b): before its capture its root is its build's, which this stage does not
// admit, so it is neither charged nor a size that cannot be told, nor one a listing should read.
func TestABuildingGoldenIsChargedOnlyOnceItsDiskIsRead(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t)

	g, b, err := a.RequestGoldenBuild(ctx, GoldenBuildRequest{
		Scope: "acme/test", RepositoryID: 7777, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	if got := unreadOf(t, a); len(got) != 0 {
		t.Fatalf("a listing should read %v of a build with no disk, want nothing", got)
	}

	listing := listingHost(t, a)
	listStore(t, a, listing, []string{g.ID}, nil)

	if charged, unknown := goldenCharges(t, a); charged != 0 || unknown != 0 {
		t.Fatalf("a build with no disk read is charged %d (%d unknown), want nothing", charged, unknown)
	}

	if got := unenforced(t, a); len(got) != 0 {
		t.Fatalf("a build with no disk read is said not yet held in %+v, want counted nowhere", got)
	}

	if err := a.RecordGoldenDiskBytes(ctx, g.ID, 8<<30); err != nil {
		t.Fatalf("RecordGoldenDiskBytes: %v", err)
	}

	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Fatalf("a build whose disk was read is charged %d, want 8 GiB", charged)
	}

	if err := a.FailGolden(ctx, g.ID, workspace.GoldenBuilding, "test"); err != nil {
		t.Fatalf("FailGolden: %v", err)
	}

	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Fatalf("a failed build whose builder is not gone is charged %d, want its disk", charged)
	}

	if err := a.MarkComputeGone(ctx, b.ID, b.Epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	// ITS BUILDER GONE, IT IS CHARGED UNTIL ITS FAMILY'S RECLAIM IS PROVED (#516 stage 4b).
	if charged, _ := goldenCharges(t, a); charged != 8<<30 {
		t.Fatalf("a failed build whose builder is gone is charged %d, want its disk until its reclaim is proved",
			charged)
	}

	settle(t, a, listing, nil)

	if charged, _ := goldenCharges(t, a); charged != 0 {
		t.Errorf("a failed build a listing proved its family gone of is charged %d, want nothing", charged)
	}
}

// A GOLDEN'S UNREAD DISK IS HELD TO THE LIMIT ONLY ONCE A LISTING THAT SHOULD HAVE READ IT COULD NOT (#516
// stage 4): one asked after the golden was read as unread, never one asked before, whatever the clocks say;
// until then it refuses nothing and the store says so; once it is so marked it is a charge that cannot be
// told, which refuses what the deployment's limit sums, until a listing reads it.
func TestAnUnreadGoldenIsHeldToTheLimitOnlyOnceAListingMissesIt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)

	// A GOLDEN FROM BEFORE ITS DISK WAS READ, beside a later one whose disk was.
	old := publishedGolden(t, a, epoch)
	g := readDisk(t, a, publishedGolden(t, a, epoch))

	if got, err := a.Golden(ctx, old.ID); err != nil || got.DiskBytes != 0 {
		t.Fatalf("the earlier golden is at %d (%v), want unread", got.DiskBytes, err)
	}

	a.storage = StorageLimits{Deployment: int64(config.TiB)}
	epoch = listingHost(t, a)

	if _, err := storageCreate(t, a, g, "before", "octocat", 583231); err != nil {
		t.Fatalf("before its store was listed, an unread golden refused a create: %v", err)
	}

	if got := unenforced(t, a); !slices.Equal(got, []UnenforcedStore{{Store: wsStore, Goldens: 2}}) {
		t.Fatalf("before its store was listed the unenforced stores are %+v, want both of %s's goldens", got, wsStore)
	}

	if got := unreadOf(t, a); !slices.Equal(got, []string{old.ID}) {
		t.Fatalf("a listing should read %v, want the unread golden %s alone", got, old.ID)
	}

	// A LISTING THAT WAS NOT LOOKING FOR IT, as one asked before it was published: still not held.
	listStore(t, a, epoch, nil, nil)

	if got := unenforced(t, a); !slices.Equal(got, []UnenforcedStore{{Store: wsStore, Goldens: 1, Listed: true}}) {
		t.Fatalf("after a listing not looking for it the unenforced stores are %+v, want it alone, listed", got)
	}

	if charged, unknown := goldenCharges(t, a); charged != 8<<30 || unknown != 0 {
		t.Fatalf("after a listing not looking for it the goldens are charged %d (%d unknown), want the read "+
			"one's 8 GiB alone", charged, unknown)
	}

	if _, err := storageCreate(t, a, g, "unlooked", "octocat", 583231); err != nil {
		t.Fatalf("after a listing not looking for it, an unread golden refused a create: %v", err)
	}

	listStore(t, a, epoch, unreadOf(t, a), nil)

	if _, unknown := goldenCharges(t, a); unknown != 1 {
		t.Fatalf("once a listing that should have read it could not, %d goldens are unknown, want 1", unknown)
	}

	if got := unenforced(t, a); len(got) != 0 {
		t.Fatalf("once missed the unenforced stores are %+v, want none", got)
	}

	if got := unreadOf(t, a); len(got) != 0 {
		t.Fatalf("a listing should read %v of goldens already missed, want nothing", got)
	}

	if _, err := storageCreate(t, a, g, "unknown", "octocat", 583231); !errors.Is(err, ErrStorageCap) ||
		!strings.Contains(err.Error(), old.ID) {
		t.Fatalf("once missed, a create answered %v, want a storage refusal naming %s", err, old.ID)
	}

	listStore(t, a, epoch, nil, map[string]int64{old.BuilderCompute: 8 << 30})

	if charged, unknown := goldenCharges(t, a); charged != 16<<30 || unknown != 0 {
		t.Fatalf("once read, the goldens are charged %d (%d unknown), want 16 GiB", charged, unknown)
	}

	if _, err := storageCreate(t, a, g, "read", "octocat", 583231); err != nil {
		t.Errorf("once its store's listing read it, a create that fits was refused: %v", err)
	}
}

// A GOLDEN ON A STORE ACKNOWLEDGED LOST IS CHARGED NOTHING (#516 stage 4): an operator's acknowledgement
// that the store is gone for good took its goldens' disks with it, so one whose size could never again be
// read refuses nothing.
func TestAGoldenOnALostStoreIsChargedNothing(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)
	g := readDisk(t, a, publishedGolden(t, a, epoch))
	publishedGolden(t, a, epoch)

	listStore(t, a, listingHost(t, a), unreadOf(t, a), nil)

	if charged, unknown := goldenCharges(t, a); charged != 8<<30 || unknown != 1 {
		t.Fatalf("the goldens are charged %d (%d unknown), want the read one's 8 GiB and the unread one unknown",
			charged, unknown)
	}

	if got, err := a.Golden(ctx, g.ID); err != nil || got.DiskBytes != 8<<30 {
		t.Fatalf("the earlier golden is at %d (%v), want its 8 GiB", got.DiskBytes, err)
	}

	// ITS ONE HOST DECOMMISSIONED, AS A STORE ACKNOWLEDGED LOST MUST HAVE.
	if _, err := a.Decommission(ctx, DecommissionRequest{Node: wsHost, Actor: "ops", Force: true}); err != nil {
		t.Fatalf("Decommission: %v", err)
	}

	if _, err := a.AcknowledgeLostStore(ctx, wsStore, "ops", "the cluster burned"); err != nil {
		t.Fatalf("AcknowledgeLostStore: %v", err)
	}

	if charged, unknown := goldenCharges(t, a); charged != 0 || unknown != 0 {
		t.Errorf("goldens on a store acknowledged lost are charged %d (%d unknown), want nothing", charged, unknown)
	}

	if got := unenforced(t, a); len(got) != 0 {
		t.Errorf("goldens on a store acknowledged lost are said not yet held in %+v, want counted nowhere", got)
	}
}

// A NODE'S REGISTRATION BUILDS IN A STORE ONLY AT ITS EPOCH, IN THAT STORE, AT THE WIRE ASKED (#516 stage 4):
// what a reclaim's answer is held to before a golden's removal is recorded.
func TestANodeBuildsInAStoreOnlyAsItsCurrentRegistrationSays(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t)
	epoch := listingHost(t, a)

	unnamedReg := testRegistration("unnamed", config.ProviderFirecracker)
	unnamedReg.Incarnation = ""
	unnamedReg.WireMax, unnamedReg.WireVersion = GoldenDisksWireVersion, GoldenDisksWireVersion
	unnamedReg.RunsWorkspaces, unnamedReg.BuildsGoldens, unnamedReg.GoldenStore = true, true, wsStore

	unnamed, err := a.RegisterNode(ctx, unnamedReg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	for _, tc := range []struct {
		name        string
		node        string
		incarnation string
		epoch       int64
		store       string
		wire        int
		want        bool
	}{
		{"its registration", wsHost, wsHolder, epoch, wsStore, GoldenListingProofWireVersion, true},
		{"an earlier registration", wsHost, wsHolder, epoch - 1, wsStore, 0, false},
		{"another process", wsHost, "another-process", epoch, wsStore, 0, false},
		{"no process named", wsHost, "", epoch, wsStore, 0, false},
		{"another store", wsHost, wsHolder, epoch, "ceph:other/pool", 0, false},
		{"a wire it is below", wsHost, wsHolder, epoch, wsStore, GoldenListingProofWireVersion + 1, false},
		{"a node never registered", "nobody", wsHolder, epoch, wsStore, 0, false},
		{"a registration that named no process", "unnamed", "", unnamed, wsStore, 0, false},
	} {
		if got, err := a.NodeBuildsIn(ctx, tc.node, tc.incarnation, tc.epoch, tc.store, tc.wire); err != nil ||
			got != tc.want {
			t.Errorf("%s: NodeBuildsIn = %t (%v), want %t", tc.name, got, err, tc.want)
		}
	}
}

// WHAT THE DEPLOYMENT'S LIMIT SUMS IS NEVER ADDED PAST AN INT64 (#516 stage 4), in what billet check and billet
// status say.
func TestTheDeploymentsTotalNeverOverflows(t *testing.T) {
	t.Parallel()

	if got := (StorageCharges{Charged: 3, GoldensCharged: 4}).Total(); got != 7 {
		t.Errorf("3 and 4 total %d", got)
	}

	if got := (StorageCharges{Charged: math.MaxInt64 - 1, GoldensCharged: 4}).Total(); got != math.MaxInt64 {
		t.Errorf("a total past an int64 is %d, want the most one holds", got)
	}
}
