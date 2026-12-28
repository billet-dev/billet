package workspacectl

import (
	"context"
	"database/sql"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/workspace"
)

// listingWire answers CommandGoldenDisks with disks, as each node's process at the wire and registration
// epoch targets names, and every other command OK; it records which nodes were asked to list.
type listingWire struct {
	mu      sync.Mutex
	targets map[string]nodeplane.WorkspaceTarget
	disks   []nodeapi.GoldenDisk
	listed  []string
	// during runs once, while the next listing is answered.
	during func()
	// absent answers a listing OK with no listing in it, failing answers it refused, and unwhole answers it
	// without saying it was whole, as a node that could not hold it to its store would.
	absent, failing, unwhole bool
	// reclaiming runs once, while the next reclaim is answered.
	reclaiming func()
	// reclaims are the fences and bodies every reclaim was asked with.
	reclaims []reclaimAsk
	// listings are the fences every listing was asked with, and listingStores the stores each named.
	listings      []nodeplane.WorkspaceDispatch
	listingStores []string
	// refusing are the nodes whose reclaims are refused.
	refusing map[string]bool
	// removals are the hosts asked to remove a copy of a golden, and the fence each command was held to.
	removals map[string]nodeplane.WorkspaceDispatch
	// removalOf are the providers those commands named to their nodes.
	removalOf []config.ProviderKind
}

// reclaimAsk is one reclaim as the plane asked it.
type reclaimAsk struct {
	fence nodeplane.WorkspaceDispatch
	body  nodeapi.WorkspaceCommand
}

func (w *listingWire) target(node string, wire int, epoch int64) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.targets[node] = nodeplane.WorkspaceTarget{Node: node, Incarnation: netHolder, LedgerEpoch: epoch, Wire: wire}
}

func (w *listingWire) say(disks []nodeapi.GoldenDisk) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.disks = disks
}

func (w *listingWire) WorkspaceTargetOf(name string) (nodeplane.WorkspaceTarget, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	t, ok := w.targets[name]

	return t, ok
}

func (w *listingWire) WorkspaceCommand(_ context.Context, node string, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand, fence nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	switch kind {
	case nodeapi.CommandGoldenDisks:
	case nodeapi.CommandGoldenReclaim:
		w.reclaims = append(w.reclaims, reclaimAsk{fence: fence, body: body})

		if w.refusing[node] {
			return nodeapi.CommandResult{OK: false, Error: "could not read which store this node is on",
				Workspace: &nodeapi.WorkspaceResult{}}, "", nil
		}

		if w.reclaiming != nil {
			w.reclaiming()
			w.reclaiming = nil
		}

		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Reclaimed: body.Builders}}, "", nil
	case nodeapi.CommandGoldenRemove:
		if w.removals == nil {
			w.removals = map[string]nodeplane.WorkspaceDispatch{}
		}

		w.removals[node] = fence
		w.removalOf = append(w.removalOf, body.Provider)

		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}, "", nil
	default:
		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}, "", nil
	}

	w.listed = append(w.listed, node)
	w.listings = append(w.listings, fence)
	w.listingStores = append(w.listingStores, body.Store)

	if w.absent {
		return nodeapi.CommandResult{OK: true}, "", nil
	}

	if w.failing {
		return nodeapi.CommandResult{OK: false, Error: "rbd ls timed out", Workspace: &nodeapi.WorkspaceResult{}}, "",
			nil
	}

	// WHOLE, AS A NODE AT THE WIRE THAT HOLDS ITS LISTING TO THE NAMED STORE SAYS IT; netStore is every host's here.
	listed := body.Store == netStore && w.targets[node].Wire >= nodeapi.VersionGoldenListingProof && !w.unwhole

	if w.during != nil {
		w.during()
		w.during = nil
	}

	disks := slices.Clone(w.disks)
	// A PROCESS BELOW THE WIRE SAYS NO SIZE, as its client drops the field.
	if w.targets[node].Wire < nodeapi.VersionGoldenStorage {
		for i := range disks {
			disks[i].Bytes = 0
		}
	}

	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Disks: disks, Listed: listed}}, "", nil
}

// listCount is how many listings were asked.
func (w *listingWire) listCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()

	return len(w.listed)
}

// listedSince is the nodes asked to list since the first n listings.
func (w *listingWire) listedSince(n int) []string {
	w.mu.Lock()
	defer w.mu.Unlock()

	return slices.Clone(w.listed[n:])
}

// registerAt registers node, building in netStore, at wire, and answers its epoch.
func registerAt(t *testing.T, a *alloc.Allocator, node string, wire int) int64 {
	t.Helper()

	epoch, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: node, Incarnation: netHolder, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB,
		RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: netStore,
		WireMin: 12, WireMax: wire, WireVersion: wire,
	})
	if err != nil {
		t.Fatalf("RegisterNode at %d: %v", wire, err)
	}

	return epoch
}

// unreadGolden carries a repository golden's build on netHost through every step the controller takes
// until it is published, or, under a storage limit, retired in its place since its capture read no disk.
func unreadGolden(t *testing.T, a *alloc.Allocator) workspace.Golden {
	t.Helper()

	ctx := t.Context()

	g, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/app", RepositoryID: 7777, Image: netImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	next, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, netHolder)
	if err == nil {
		next, err = a.MarkComputeRunning(ctx, b.ID, next)
	}

	if err == nil {
		err = a.RecordGoldenEvidence(ctx, b.ID, next, netHolder, netDeployment, workspace.GoldenEvidence{
			Deployment: netDeployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g1", Fingerprint: netFingerprint,
			Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err == nil {
		err = a.MarkComputeGone(ctx, b.ID, next, workspace.ProofTeardownStopped, "")
	}

	if err == nil {
		err = a.PublishGolden(ctx, g.ID)
	}

	if err != nil {
		t.Fatalf("carry the golden's build: %v", err)
	}

	if g, err = a.Golden(ctx, g.ID); err != nil || g.DiskBytes != 0 ||
		(g.State != workspace.GoldenPublished && g.State != workspace.GoldenRetired) {
		t.Fatalf("the golden is %s at %d (%v), want published or retired, unread", g.State, g.DiskBytes, err)
	}

	return g
}

// A CONTROLLER AT WIRE 135 OVER NODES AT 134 HOLDS NO STORE'S UNREAD GOLDENS TO THE LIMIT UNTIL A HOST OF IT
// AT THE WIRE LISTS IT (#516 stage 4), and says so per store: a listing by a process below the wire, or by
// a registration other than the one asked, records nothing; a host at the wire is asked before one below it;
// once one lists the store an unread golden is a charge that cannot be told, until a listing reads it.
func TestAStoreIsHeldToTheLimitOnlyOnceAHostAtTheWireListsIt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	db, err := state.Open(ctx, ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, nil,
		alloc.WithStorageLimits(alloc.StorageLimits{Deployment: int64(config.TiB)}))
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	// BOTH HOSTS OF THE STORE AT 134, the one that sorts first by name included.
	const older = "fc-0"

	wire := &listingWire{targets: map[string]nodeplane.WorkspaceTarget{}}
	wire.target(older, nodeapi.VersionGoldenStorage-1, registerAt(t, a, older, nodeapi.VersionGoldenStorage-1))
	epoch := registerAt(t, a, netHost, nodeapi.VersionGoldenStorage-1)
	wire.target(netHost, nodeapi.VersionGoldenStorage-1, epoch)

	g := unreadGolden(t, a)
	wire.say([]nodeapi.GoldenDisk{{Builder: g.BuilderCompute, Deployment: netDeployment, Bytes: 10 << 30}})

	c, err := New(a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	// failing is what a pass that fails must say, none for a pass that must not.
	failing := ""

	held := func(t *testing.T, step string, unknown int64, stores []alloc.UnenforcedStore) {
		t.Helper()

		if err := c.reclaimSweep(ctx); (err == nil) != (failing == "") ||
			(err != nil && !strings.Contains(err.Error(), failing)) {
			t.Fatalf("%s: reclaimSweep answered %v, want an error saying %q", step, err, failing)
		}

		charges, err := a.WorkspaceStorageCharges(ctx)
		if err != nil {
			t.Fatalf("%s: WorkspaceStorageCharges: %v", step, err)
		}

		if charges.GoldensUnknown != unknown || !slices.Equal(charges.UnenforcedStores, stores) {
			t.Fatalf("%s: %d goldens unknown, stores not yet held %+v; want %d and %+v", step,
				charges.GoldensUnknown, charges.UnenforcedStores, unknown, stores)
		}
	}

	notYet := []alloc.UnenforcedStore{{Store: netStore, Goldens: 1}}

	held(t, "every host below the wire", 0, notYet)

	// ONE OF THEM LISTED IT, ITS RECLAIM DONE: no other host below the wire is asked what it could not measure.
	if got := wire.listedSince(0); !slices.Equal(got, []string{older}) {
		t.Fatalf("with every host below the wire the store was listed by %v, want %s alone", got, older)
	}

	// A REGISTRATION AT THE WIRE WHOSE PROCESS THE WIRE STILL NAMES BELOW IT, then one it names at it under the
	// earlier registration's epoch: neither is the word of the registration that would record it.
	next := registerAt(t, a, netHost, nodeapi.VersionGoldenStorage)
	wire.target(netHost, nodeapi.VersionGoldenStorage-1, next)
	held(t, "a process below the wire under a registration at it", 0, notYet)

	wire.target(netHost, nodeapi.VersionGoldenStorage, epoch)
	held(t, "a process at the wire under an earlier registration's epoch", 0, notYet)

	// AN ANSWER AT THE WIRE THAT CARRIES NO LISTING IS NONE, never an empty store.
	wire.target(netHost, nodeapi.VersionGoldenStorage, next)
	wire.mu.Lock()
	wire.absent = true
	wire.mu.Unlock()

	failing = "its answer carried no listing"
	held(t, "an answer carrying no listing", 0, notYet)

	failing = ""

	wire.mu.Lock()
	wire.absent = false
	wire.mu.Unlock()

	// THE HOST AT THE WIRE, ASKED BEFORE THE ONE BELOW IT THAT SORTS FIRST, LISTS IT WITHOUT READING THE GOLDEN,
	// and once it has, and the store has nothing to reclaim, the one below it is not asked.
	wire.say([]nodeapi.GoldenDisk{{Builder: g.BuilderCompute, Deployment: netDeployment}})

	before := wire.listCount()
	held(t, "a listing at the wire that could not read it", 1, nil)

	if got := wire.listedSince(before); !slices.Equal(got, []string{netHost}) {
		t.Fatalf("the pass listed the store by %v, want %s alone, the host at the wire", got, netHost)
	}

	// A MEASURING LISTING IS ASKED OF THE PROCESS ITS REGISTRATION NAMES, AT THE WIRE.
	wire.mu.Lock()
	fence := wire.listings[len(wire.listings)-1]
	wire.mu.Unlock()

	if fence.Incarnation != netHolder || fence.MinWire != nodeapi.VersionGoldenStorage {
		t.Fatalf("the measuring listing was asked fenced to %+v, want %s at wire %d", fence, netHolder,
			nodeapi.VersionGoldenStorage)
	}

	// A FAMILY OF ANOTHER DEPLOYMENT'S, OR SAID PAST WHAT A DISK CAN BE, READS NOTHING.
	wire.say([]nodeapi.GoldenDisk{{Builder: g.BuilderCompute, Deployment: "someone-else", Bytes: 10 << 30},
		{Builder: g.BuilderCompute, Deployment: netDeployment, Bytes: 1 << 51}})
	held(t, "a listing saying only what is not the golden's", 1, nil)

	wire.say([]nodeapi.GoldenDisk{{Builder: g.BuilderCompute, Deployment: netDeployment, Bytes: 10 << 30}})
	held(t, "a listing that read it", 0, nil)

	if got, err := a.Golden(ctx, g.ID); err != nil || got.DiskBytes != 10<<30 {
		t.Fatalf("the golden's disk is %d (%v), want the 10 GiB its store's listing said", got.DiskBytes, err)
	}

	// A GOLDEN PUBLISHED WHILE A LISTING IS ANSWERED IS NONE IT SHOULD HAVE SEEN: not yet held, until the next.
	wire.mu.Lock()
	wire.during = func() { unreadGolden(t, a) }
	wire.mu.Unlock()
	held(t, "a golden published while its store was listed", 0,
		[]alloc.UnenforcedStore{{Store: netStore, Goldens: 1, Listed: true}})
	held(t, "the next listing, which could not read it", 1, nil)
}

// A GOLDEN'S REMOVAL IS RECORDED ONLY FROM A RECLAIM ANSWERED BY A REGISTRATION STILL BUILDING IN ITS STORE
// (#516 stage 4): a host that registered again while it answered says nothing of the store the golden's
// disk is in, so its charge stays until a reclaim of the registration that serves it now.
func TestAGoldensRemovalIsRecordedOnlyFromItsStoresRegistration(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	db, err := state.Open(ctx, ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	epoch := registerAt(t, a, netHost, nodeapi.VersionGoldenStorage)
	wire := &listingWire{targets: map[string]nodeplane.WorkspaceTarget{}}
	wire.target(netHost, nodeapi.VersionGoldenStorage, epoch)

	g := unreadGolden(t, a)

	if err := a.RetireGolden(ctx, g.ID); err != nil {
		t.Fatalf("RetireGolden: %v", err)
	}

	if err := a.BeginGoldenRemoval(ctx, g.ID); err != nil {
		t.Fatalf("BeginGoldenRemoval: %v", err)
	}

	c, err := New(a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	removing := func() workspace.Golden {
		t.Helper()

		got, err := a.Golden(ctx, g.ID)
		if err != nil {
			t.Fatalf("Golden: %v", err)
		}

		return got
	}

	var again int64

	wire.mu.Lock()
	wire.reclaiming = func() { again = registerAt(t, a, netHost, nodeapi.VersionGoldenStorage) }
	wire.mu.Unlock()

	if err := c.remove(ctx, removing()); err == nil {
		t.Fatal("a reclaim answered by a host that registered again while it answered was believed")
	}

	if got := removing(); got.State != workspace.GoldenRemoving {
		t.Fatalf("after a reclaim answered across a registration the golden is %s, want still removing", got.State)
	}

	// THE REGISTRATION THAT SERVES IT NOW, ASKED AGAIN, PROVES IT.
	wire.target(netHost, nodeapi.VersionGoldenStorage, again)

	if err := c.remove(ctx, removing()); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if got := removing(); got.State != workspace.GoldenRemoved {
		t.Errorf("after a reclaim by the registration serving its store the golden is %s, want removed", got.State)
	}

	// EVERY RECLAIM WAS FENCED TO THE PROCESS ITS REGISTRATION NAMES, AND NAMED THE GOLDEN'S STORE, which a
	// host at the wire reclaims from alone.
	wire.mu.Lock()
	defer wire.mu.Unlock()

	if len(wire.reclaims) != 2 {
		t.Fatalf("%d reclaims were asked, want 2", len(wire.reclaims))
	}

	for i, ask := range wire.reclaims {
		if ask.fence.Incarnation != netHolder || ask.body.Store != g.StoreID {
			t.Errorf("reclaim %d was asked of %q naming store %q, want %q and %q", i, ask.fence.Incarnation,
				ask.body.Store, netHolder, g.StoreID)
		}
	}
}

// A LISTING AT THE WIRE THAT CANNOT BE RECORDED LEAVES THE STORE TO THE NEXT HOST OF IT AT THE WIRE (#516
// stage 4): one whose registration the plane's target no longer names answers, but is no word on the store,
// and another host of the store that is is asked in the same pass.
func TestAListingThatCannotBeRecordedLeavesTheStoreToTheNextHost(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	db, err := state.Open(ctx, ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	// BOTH AT THE WIRE; THE ONE THAT SORTS FIRST TARGETED UNDER AN EPOCH ITS LEDGER DOES NOT HOLD.
	const stale = "fc-0"

	wire := &listingWire{targets: map[string]nodeplane.WorkspaceTarget{}}
	wire.target(stale, nodeapi.VersionGoldenStorage, registerAt(t, a, stale, nodeapi.VersionGoldenStorage)+100)
	wire.target(netHost, nodeapi.VersionGoldenStorage, registerAt(t, a, netHost, nodeapi.VersionGoldenStorage))

	g := unreadGolden(t, a)
	wire.say([]nodeapi.GoldenDisk{{Builder: g.BuilderCompute, Deployment: netDeployment}})

	c, err := New(a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	if err := c.reclaimSweep(ctx); err != nil {
		t.Fatalf("reclaimSweep: %v", err)
	}

	wire.mu.Lock()
	listed := slices.Clone(wire.listed)
	wire.mu.Unlock()

	if !slices.Equal(listed, []string{stale, netHost}) {
		t.Fatalf("the store was asked of %v, want %s and then %s", listed, stale, netHost)
	}

	charges, err := a.WorkspaceStorageCharges(ctx)
	if err != nil || charges.GoldensUnknown != 1 || len(charges.UnenforcedStores) != 0 {
		t.Errorf("after the pass %d goldens are unknown, stores not yet held %+v (%v); want the next host's "+
			"listing recorded", charges.GoldensUnknown, charges.UnenforcedStores, err)
	}
}

// A HOST OF ITS STORE THAT CANNOT PROVE ITS STORE NEVER HOLDS A GOLDEN'S REMOVAL FOR ANOTHER THAT CAN (#516
// stage 4): each is asked in turn, and the first proof records the removal.
func TestAGoldensRemovalIsAskedOfEachHostOfItsStore(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	db, err := state.Open(ctx, ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	const unprovable = "fc-0"

	wire := &listingWire{targets: map[string]nodeplane.WorkspaceTarget{}, refusing: map[string]bool{unprovable: true}}
	wire.target(unprovable, nodeapi.VersionGoldenStorage, registerAt(t, a, unprovable, nodeapi.VersionGoldenStorage))
	wire.target(netHost, nodeapi.VersionGoldenStorage, registerAt(t, a, netHost, nodeapi.VersionGoldenStorage))

	g := unreadGolden(t, a)

	if err := a.RetireGolden(ctx, g.ID); err != nil {
		t.Fatalf("RetireGolden: %v", err)
	}

	if err := a.BeginGoldenRemoval(ctx, g.ID); err != nil {
		t.Fatalf("BeginGoldenRemoval: %v", err)
	}

	if g, err = a.Golden(ctx, g.ID); err != nil {
		t.Fatalf("Golden: %v", err)
	}

	c, err := New(a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	if err := c.remove(ctx, g); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if got, err := a.Golden(ctx, g.ID); err != nil || got.State != workspace.GoldenRemoved {
		t.Fatalf("with one host of its store that could prove it, the golden is %s (%v), want removed", got.State, err)
	}

	wire.mu.Lock()
	defer wire.mu.Unlock()

	var asked []string
	for _, ask := range wire.reclaims {
		asked = append(asked, ask.fence.Incarnation)
	}

	if len(wire.reclaims) != 2 {
		t.Errorf("%d reclaims were asked (%v), want one of each host", len(wire.reclaims), asked)
	}
}

// A GOLDEN'S REMOVAL IS ASKED OF ITS STORE'S ONLY HOST WHILE IT IS CORDONED (#516 stage 4): a host that drains
// still reclaims, so the golden's charge never outlives its disk because no host of its store takes work.
func TestAGoldensRemovalIsAskedOfACordonedHost(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	db, err := state.Open(ctx, ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	wire := &listingWire{targets: map[string]nodeplane.WorkspaceTarget{}}
	wire.target(netHost, nodeapi.VersionGoldenStorage, registerAt(t, a, netHost, nodeapi.VersionGoldenStorage))

	g := unreadGolden(t, a)

	if err := a.RetireGolden(ctx, g.ID); err != nil {
		t.Fatalf("RetireGolden: %v", err)
	}

	if err := a.BeginGoldenRemoval(ctx, g.ID); err != nil {
		t.Fatalf("BeginGoldenRemoval: %v", err)
	}

	if err := a.CordonNode(ctx, netHost, "ops"); err != nil {
		t.Fatalf("CordonNode: %v", err)
	}

	if g, err = a.Golden(ctx, g.ID); err != nil {
		t.Fatalf("Golden: %v", err)
	}

	c, err := New(a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	if err := c.remove(ctx, g); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if got, err := a.Golden(ctx, g.ID); err != nil || got.State != workspace.GoldenRemoved {
		t.Errorf("with its store's only host cordoned, the golden is %s (%v), want removed", got.State, err)
	}
}

// AN ORPHAN RECLAIM A HOST FAILED IS ASKED OF THE NEXT HOST OF ITS STORE (#516 stage 4), even once the store
// is measured: one host that cannot reclaim never keeps a family no golden names in the store for good.
func TestAFailedOrphanReclaimIsAskedOfTheNextHost(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	db, err := state.Open(ctx, ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	const failing = "fc-0"

	wire := &listingWire{targets: map[string]nodeplane.WorkspaceTarget{}, refusing: map[string]bool{failing: true}}
	wire.target(failing, nodeapi.VersionGoldenStorage, registerAt(t, a, failing, nodeapi.VersionGoldenStorage))
	wire.target(netHost, nodeapi.VersionGoldenStorage, registerAt(t, a, netHost, nodeapi.VersionGoldenStorage))
	wire.say([]nodeapi.GoldenDisk{{Builder: "0123456789abcdef0123456789abcdef", Deployment: netDeployment, Bytes: 8 << 30}})

	c, err := New(a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	if err := c.reclaimSweep(ctx); err == nil || !strings.Contains(err.Error(), failing) {
		t.Fatalf("reclaimSweep answered %v, want the failed reclaim on %s said", err, failing)
	}

	wire.mu.Lock()
	defer wire.mu.Unlock()

	if len(wire.reclaims) != 2 || wire.reclaims[1].fence.Incarnation != "" ||
		!slices.Equal(wire.reclaims[1].body.Builders, []string{"0123456789abcdef0123456789abcdef"}) {
		t.Errorf("the orphan's reclaims were %+v, want one of each host, the second for the orphan", wire.reclaims)
	}
}

// A FAILED BUILD'S FAMILY IS CHARGED UNTIL A RECORDED LISTING OF ITS STORE PROVES IT GONE (#516 stage 4b): one that
// failed before migration 178, its builder gone and its disk unread, owes its proof once a listing at the wire
// finds its family and says its size; the orphan sweep's own reclaim ends nothing; a listing that fails settles
// nothing; and a failed golden whose builder was proved gone only while a listing was answered is no golden
// that listing judges.
func TestAFailedBuildsFamilyIsChargedUntilAListingProvesItGone(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	db, err := state.Open(ctx, ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	epoch := registerAt(t, a, netHost, nodeapi.VersionGoldenListingProof)
	wire := &listingWire{targets: map[string]nodeplane.WorkspaceTarget{}}
	wire.target(netHost, nodeapi.VersionGoldenListingProof, epoch)

	// fail fails a build of scope; its builder runs, at the epoch answered.
	fail := func(scope string, repository int64) (workspace.Golden, workspace.Compute, int64) {
		t.Helper()

		g, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
			Scope: scope, RepositoryID: repository, Image: netImage, VCPU: 2, Memory: 4 * config.GiB,
			RequestedBy: "test",
		})
		if err != nil {
			t.Fatalf("RequestGoldenBuild: %v", err)
		}

		running, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, netHolder)
		if err == nil {
			running, err = a.MarkComputeRunning(ctx, b.ID, running)
		}

		if err == nil {
			err = a.FailGolden(ctx, g.ID, workspace.GoldenBuilding, "test")
		}

		if err != nil {
			t.Fatalf("fail the golden's build: %v", err)
		}

		return g, b, running
	}

	// ONE THAT FAILED BEFORE MIGRATION 178, ITS BUILDER GONE, ITS DISK UNREAD.
	old, oldBuilder, running := fail("acme/app", 7777)

	if err := a.MarkComputeGone(ctx, oldBuilder.ID, running, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE goldens SET family_owed = 0 WHERE id = ?`, old.ID)
		if err != nil {
			return err
		}

		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("writing the golden as one that failed before migration 178 changed %d rows (%v)", n, err)
		}

		return nil
	}); err != nil {
		t.Fatalf("write the golden as one that failed before migration 178: %v", err)
	}

	c, err := New(a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	charged := func(t *testing.T, step string, want int64) {
		t.Helper()

		charges, err := a.WorkspaceStorageCharges(ctx)
		if err != nil {
			t.Fatalf("%s: WorkspaceStorageCharges: %v", step, err)
		}

		if charges.GoldensCharged != want || charges.GoldensUnknown != 0 {
			t.Fatalf("%s: the goldens are charged %d (%d unknown), want %d", step, charges.GoldensCharged,
				charges.GoldensUnknown, want)
		}
	}

	sweep := func(t *testing.T, step string, failing string) {
		t.Helper()

		if err := c.reclaimSweep(ctx); (err == nil) != (failing == "") ||
			(err != nil && !strings.Contains(err.Error(), failing)) {
			t.Fatalf("%s: reclaimSweep answered %v, want an error saying %q", step, err, failing)
		}
	}

	// A LISTING AT THE WIRE FINDS ITS FAMILY AND SAYS ITS SIZE: it owes its proof, charged its disk; the orphan
	// sweep reclaims it, unfenced, and that ends nothing.
	wire.say([]nodeapi.GoldenDisk{{Builder: oldBuilder.ID, Deployment: netDeployment, Bytes: 8 << 30}})
	sweep(t, "a listing that finds its family", "")
	charged(t, "a listing that finds its family", 8<<30)

	// ASKED OF THE PROCESS ITS REGISTRATION NAMES, AT THE WIRE THAT HOLDS IT TO ITS STORE, NAMING THAT STORE.
	wire.mu.Lock()
	fence, store := wire.listings[len(wire.listings)-1], wire.listingStores[len(wire.listingStores)-1]
	wire.mu.Unlock()

	if fence.Incarnation != netHolder || fence.MinWire != nodeapi.VersionGoldenListingProof || store != netStore {
		t.Fatalf("the settling listing was asked fenced to %+v naming %q, want %s at wire %d naming %s", fence, store,
			netHolder, nodeapi.VersionGoldenListingProof, netStore)
	}

	wire.mu.Lock()
	reclaimed := slices.Clone(wire.reclaims)
	wire.reclaims = nil
	wire.mu.Unlock()

	if len(reclaimed) != 1 || reclaimed[0].fence.Incarnation != "" ||
		!slices.Equal(reclaimed[0].body.Builders, []string{oldBuilder.ID}) {
		t.Fatalf("the orphan sweep asked %+v, want one unfenced reclaim of %s", reclaimed, oldBuilder.ID)
	}

	// A FAMILY THE STORE COULD NOT OPEN, which says no deployment, is still there.
	wire.say([]nodeapi.GoldenDisk{{Builder: oldBuilder.ID}})
	sweep(t, "a listing that could not open its family", "")
	charged(t, "a listing that could not open its family", 8<<30)

	// A LISTING THAT DID NOT SAY IT WAS WHOLE SETTLES NOTHING, as one from a process below the wire that holds it to
	// its store.
	wire.say(nil)
	wire.target(netHost, nodeapi.VersionGoldenStorage, epoch)
	sweep(t, "a listing that did not say it was whole", "")
	charged(t, "a listing that did not say it was whole", 8<<30)
	wire.target(netHost, nodeapi.VersionGoldenListingProof, epoch)

	// NOR ONE FROM A PROCESS AT THE WIRE THAT DID NOT SAY IT WAS WHOLE, which is no answer at all.
	wire.mu.Lock()
	wire.unwhole = true
	wire.mu.Unlock()
	sweep(t, "a listing at the wire that did not say it was whole", "did not say its listing")
	charged(t, "a listing at the wire that did not say it was whole", 8<<30)

	wire.mu.Lock()
	wire.unwhole = false
	wire.mu.Unlock()

	// NOR ONE NAMING A FAMILY THAT IS NO BUILDER'S, which is no listing at all.
	wire.say([]nodeapi.GoldenDisk{{}})
	sweep(t, "a listing naming a family that is no builder's", "no builder's")
	charged(t, "a listing naming a family that is no builder's", 8<<30)

	// A LISTING THAT FAILS SETTLES NOTHING.
	wire.say(nil)
	wire.mu.Lock()
	wire.failing = true
	wire.mu.Unlock()
	sweep(t, "a listing that failed", "rbd ls timed out")
	charged(t, "a listing that failed", 8<<30)

	wire.mu.Lock()
	wire.failing = false
	wire.mu.Unlock()

	// ANOTHER, FAILING NOW, ITS DISK READ, WHOSE BUILDER IS PROVED GONE ONLY WHILE THE NEXT LISTING IS ANSWERED:
	// that listing, which holds neither family, proves the first gone and judges nothing of the second.
	late, lateBuilder, lateRunning := fail("acme/other", 7778)

	if err := a.RecordGoldenDiskBytes(ctx, late.ID, 4<<30); err != nil {
		t.Fatalf("RecordGoldenDiskBytes: %v", err)
	}

	wire.mu.Lock()
	wire.during = func() {
		if err := a.MarkComputeGone(ctx, lateBuilder.ID, lateRunning, workspace.ProofTeardownStopped, ""); err != nil {
			t.Errorf("MarkComputeGone: %v", err)
		}
	}
	wire.mu.Unlock()

	sweep(t, "a listing holding neither family", "")
	charged(t, "a listing holding neither family", 4<<30)

	if got, err := a.Golden(ctx, old.ID); err != nil || got.State != workspace.GoldenFailed {
		t.Fatalf("the earlier golden is %s (%v), want still failed", got.State, err)
	}

	// THE NEXT LISTING, ASKED ONCE ITS BUILDER WAS GONE, PROVES THE SECOND GONE.
	sweep(t, "the next listing", "")
	charged(t, "the next listing", 0)
}
