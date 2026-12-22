package workspacectl

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/workspace"
)

// holdController is a controller over a, reaching netHost as the process "one" at wire through w.
func holdController(t *testing.T, a *alloc.Allocator, epoch int64, wire int, w *fingerprintWire) *Controller {
	t.Helper()

	w.targets = map[string]nodeplane.WorkspaceTarget{
		netHost: {Node: netHost, Incarnation: "one", LedgerEpoch: epoch, Wire: wire},
	}

	c, err := New(a, w, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// A BUILD IS LAUNCHED HELD ONLY WHERE ITS PLACEMENT HELD IT, AND THEN ONLY ON A PROCESS THAT HOLDS IT (#516 stage
// 4c): one placed on a node below the wire, a ledger's from before it among them, is launched as before, with no
// hold and no floor at the wire that holds one, though its node speaks it now; one placed on a node at the wire
// is sent its reservation and its store fenced to that wire, and failed, sent nothing, where the process that
// replaced it is below it.
func TestABuildIsLaunchedHeldOnlyWhereItsPlacementHeldIt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	limit := alloc.StorageLimits{Deployment: int64(config.TiB)}

	for _, tc := range []struct {
		name           string
		placedAt, wire int
		held, failed   bool
		fence          int
	}{
		{"placed below the wire, its node now at it", nodeapi.VersionGoldenRootHold - 1, nodeapi.VersionGoldenRootHold,
			false, false, nodeapi.VersionRootBytes},
		{"placed at the wire", nodeapi.VersionGoldenRootHold, nodeapi.VersionGoldenRootHold, true, false,
			nodeapi.VersionGoldenRootHold},
		{"placed at the wire, its process now below it", nodeapi.VersionGoldenRootHold,
			nodeapi.VersionGoldenRootHold - 1, true, true, 0},
	} {
		a, g, b, epoch := limitedBuildAt(t, limit, tc.placedAt)
		if g.RootHeld != tc.held {
			t.Fatalf("%s: the build was placed held %t, want %t", tc.name, g.RootHeld, tc.held)
		}

		w := &fingerprintWire{}
		c := holdController(t, a, epoch, tc.wire, w)

		if err := c.launchBuild(ctx, g, b); err != nil {
			t.Fatalf("%s: launchBuild: %v", tc.name, err)
		}

		got, err := a.Golden(ctx, g.ID)
		if err != nil {
			t.Fatal(err)
		}

		w.mu.Lock()
		asked := append([]fingerprintAsk(nil), w.asked...)
		w.mu.Unlock()

		if tc.failed {
			if got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, "holds it") || len(asked) != 0 {
				t.Errorf("%s: the golden is %s (%q), and its host was sent %+v; want it failed saying why, nothing "+
					"sent", tc.name, got.State, got.Detail, asked)
			}

			// NEVER HANDED TO A NODE, IT OWES NOTHING: its builder refused, no family's proof owed.
			if builder, err := a.WorkspaceCompute(ctx, b.ID); err != nil || builder.Phase != workspace.PhaseRefused {
				t.Errorf("%s: its builder is %s (%v), want refused", tc.name, builder.Phase, err)
			}

			continue
		}

		if len(asked) != 1 || asked[0].kind != nodeapi.CommandGoldenBuild || asked[0].fence.MinWire != tc.fence {
			t.Fatalf("%s: its host was sent %+v, want one build fenced to wire %d", tc.name, asked, tc.fence)
		}

		body := asked[0].body
		if tc.held && (!body.RootHeld || body.RootReserved != g.ReservedBytes || body.Store != netStore) {
			t.Errorf("%s: the build was sent holding %t to %d in %q, want held to %d in %s", tc.name, body.RootHeld,
				body.RootReserved, body.Store, g.ReservedBytes, netStore)
		}

		if !tc.held && (body.RootHeld || body.RootReserved != 0 || body.Store != netStore) {
			t.Errorf("%s: a build placed unheld was sent holding %t to %d in %q, want nothing held, in %s", tc.name,
				body.RootHeld, body.RootReserved, body.Store, netStore)
		}
	}
}

// A ROOT ITS NODE REFUSED PAST ITS RESERVATION FAILS ITS GOLDEN, SAYING WHAT IT NEEDS AND THE COMMAND THAT ASKS
// FOR IT AGAIN, AND THE NEXT BUILD OF ITS IMAGE RESERVES WHAT THE NODE SAID (#516 stage 4c); a root its node
// could not measure is not attempted, its golden still building and its builder placed, to be asked again.
func TestARefusedRootFailsItsGoldenNamingWhatAsksForItAgain(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	limit := alloc.StorageLimits{Deployment: int64(config.TiB)}

	// NOT MEASURED: asked again.
	a, g, b, epoch := limitedBuildAt(t, limit, nodeapi.VersionGoldenRootHold)
	w := &fingerprintWire{answer: func(kind nodeapi.CommandKind) (nodeapi.CommandResult, bool) {
		return nodeapi.CommandResult{Error: "unmeasured", Workspace: &nodeapi.WorkspaceResult{NothingStarted: true,
			NotAttempted: true, RootRefused: nodeapi.RootUnmeasured}}, kind == nodeapi.CommandGoldenBuild
	}}

	if err := holdController(t, a, epoch, nodeapi.VersionGoldenRootHold, w).launchBuild(ctx, g, b); err != nil {
		t.Fatalf("launchBuild: %v", err)
	}

	if got, err := a.Golden(ctx, g.ID); err != nil || got.State != workspace.GoldenBuilding {
		t.Fatalf("a build whose root its node could not measure is %s (%v), want still building", got.State, err)
	}

	b, err := a.WorkspaceCompute(ctx, b.ID)
	if err != nil || b.Phase != workspace.PhasePlaced {
		t.Fatalf("its builder is %s (%v), want placed, to be asked again", b.Phase, err)
	}

	// FROM A NODE BELOW THE WIRE THAT CARRIES IT, a root refusal is no word: the build fails as one that started
	// nothing, and nothing is learned.
	lowA, lowG, lowB, lowEpoch := limitedBuildAt(t, limit, nodeapi.VersionGoldenRootHold-1)
	low := &fingerprintWire{answer: func(kind nodeapi.CommandKind) (nodeapi.CommandResult, bool) {
		return nodeapi.CommandResult{Error: "over", Workspace: &nodeapi.WorkspaceResult{NothingStarted: true,
				RootRefused: nodeapi.RootOverReservation, RootNeeded: 12 << 30, RootGeneration: netImage}},
			kind == nodeapi.CommandGoldenBuild
	}}

	if err := holdController(t, lowA, lowEpoch, nodeapi.VersionGoldenRootHold-1, low).launchBuild(ctx, lowG,
		lowB); err != nil {
		t.Fatalf("launchBuild: %v", err)
	}

	if got, err := lowA.Golden(ctx, lowG.ID); err != nil || got.State != workspace.GoldenFailed ||
		got.RefusedReason != "" || got.RefusedRootBytes != 0 {
		t.Fatalf("a build a node below the wire refused is %s for %q at %d (%v), want failed with no root refusal",
			got.State, got.RefusedReason, got.RefusedRootBytes, err)
	}

	// PAST ITS RESERVATION: failed, saying so.
	w.answer = func(kind nodeapi.CommandKind) (nodeapi.CommandResult, bool) {
		return nodeapi.CommandResult{Error: "over", Workspace: &nodeapi.WorkspaceResult{NothingStarted: true,
				RootRefused: nodeapi.RootOverReservation, RootNeeded: 12 << 30, RootGeneration: netImage}},
			kind == nodeapi.CommandGoldenBuild
	}

	if err := holdController(t, a, epoch, nodeapi.VersionGoldenRootHold, w).launchBuild(ctx, g, b); err != nil {
		t.Fatalf("launchBuild: %v", err)
	}

	got, err := a.Golden(ctx, g.ID)
	if err != nil {
		t.Fatal(err)
	}

	want := "billet workspaces goldens build --scope acme/app --image " + netImage + " --vcpu 2 --memory 4GiB --plain"
	if got.State != workspace.GoldenFailed || got.RefusedRootBytes != 12<<30 || !strings.Contains(got.Detail,
		"needs 12GiB") || !strings.Contains(got.Detail, want) {
		t.Fatalf("the refused golden is %s at %d, %q; want failed at 12 GiB naming %q", got.State,
			got.RefusedRootBytes, got.Detail, want)
	}

	if builder, err := a.WorkspaceCompute(ctx, b.ID); err != nil || builder.Phase != workspace.PhaseRefused {
		t.Fatalf("its builder is %s (%v), want refused", builder.Phase, err)
	}

	next, nextBuilder, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/app", RepositoryID: 7777, Image: netImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil || next.ReservedBytes != 12<<30 {
		t.Fatalf("the next build of its image reserved %d (%v), want what its node said, 12 GiB", next.ReservedBytes,
			err)
	}

	// AND ITS NODE IS HANDED THAT RESERVATION.
	sent := &fingerprintWire{}
	if err := holdController(t, a, epoch, nodeapi.VersionGoldenRootHold, sent).launchBuild(ctx, next,
		nextBuilder); err != nil {
		t.Fatalf("launchBuild: %v", err)
	}

	if len(sent.asked) != 1 || !sent.asked[0].body.RootHeld || sent.asked[0].body.RootReserved != 12<<30 {
		t.Errorf("the next build was sent %+v, want it held to 12 GiB", sent.asked)
	}
}

// EVERY CHECK BEFORE A BUILD'S LAUNCH FAILS A BUILDER STILL PLACED OWING NOTHING (#516 stage 4c): a runner golden
// built at its tier's disk on a process now below the wire that builds at one ends its reservation at once,
// with no listing.
func TestAPlacedBuildRefusedBeforeItsLaunchOwesNothing(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, first, _, epoch := limitedBuildAt(t, alloc.StorageLimits{Deployment: int64(config.TiB)},
		nodeapi.VersionGoldenRootHold)

	// A BUILD RESERVING 8 GIB: its image's disk read at 8 GiB, which the next build reserves.
	if err := a.RecordGoldenDiskBytes(ctx, first.ID, 8<<30); err != nil {
		t.Fatal(err)
	}

	g, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/app", RepositoryID: 7777, Image: netImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil || g.ReservedBytes != 8<<30 {
		t.Fatalf("RequestGoldenBuild reserved %d (%v), want 8 GiB", g.ReservedBytes, err)
	}

	before, _, err := a.StorageTotals(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// A ROOT SIZE, as a runner golden's tier gives one, which no other kind has.
	g.Kind, g.RootDisk = workspace.GoldenRunner, 8*config.GiB

	w := &fingerprintWire{}
	if err := holdController(t, a, epoch, nodeapi.VersionGoldenDisk-1, w).launchBuild(ctx, g, b); err != nil {
		t.Fatalf("launchBuild: %v", err)
	}

	if got, err := a.Golden(ctx, g.ID); err != nil || got.State != workspace.GoldenFailed ||
		!strings.Contains(got.Detail, "it is built at a root of") {
		t.Fatalf("the golden is %s with %q (%v), want failed for its root's wire", got.State, got.Detail, err)
	}

	if after, _, err := a.StorageTotals(ctx); err != nil || after != before-8<<30 {
		t.Errorf("the storage limit sums %d after the failure (%v), want its 8 GiB reservation gone from %d", after,
			err, before)
	}

	if builder, err := a.WorkspaceCompute(ctx, b.ID); err != nil || builder.Phase != workspace.PhaseRefused {
		t.Fatalf("its builder is %s (%v), want refused, owing nothing", builder.Phase, err)
	}

	if len(w.asked) != 0 {
		t.Errorf("its host was sent %+v, want nothing", w.asked)
	}
}

// A FETCH NAMES THE STORE ITS GOLDEN IS IN (#2397), which the host reads every file of it from.
func TestAFetchNamesItsGoldensStore(t *testing.T) {
	t.Parallel()

	a, g, _, epoch := limitedBuildAt(t, alloc.StorageLimits{}, nodeapi.VersionGoldenRootHold)
	w := &fingerprintWire{answer: func(nodeapi.CommandKind) (nodeapi.CommandResult, bool) {
		return nodeapi.CommandResult{Error: "not here"}, true
	}}
	c := holdController(t, a, epoch, nodeapi.VersionGoldenRootHold, w)

	if ready, err := c.EnsureGolden(t.Context(), netHost, g); ready || err == nil {
		t.Fatalf("a refused fetch answered ready %t, %v", ready, err)
	}

	if len(w.asked) != 1 || w.asked[0].kind != nodeapi.CommandGoldenFetch || w.asked[0].body.Store != netStore {
		t.Errorf("the host was asked %+v, want one fetch of a golden in %s", w.asked, netStore)
	}
}

// A BUILD WHOSE HOST IS REGISTERED ON ANOTHER STORE NOW FAILS, NOTHING SENT (#2397), rather than wait for ever on a
// process its launch is never delivered to; one whose host names no store is could-not-tell, and is asked.
func TestABuildWhoseHostMovedStoreFails(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	for name, tc := range map[string]struct {
		store string
		want  workspace.GoldenState
		phase workspace.Phase
		asked int
	}{
		"on its store":     {netStore, workspace.GoldenBuilding, workspace.PhaseRunning, 1},
		"on another store": {"ceph:elsewhere/billet-cache", workspace.GoldenFailed, workspace.PhaseRefused, 0},
		"naming none":      {"", workspace.GoldenBuilding, workspace.PhasePlaced, 1},
	} {
		a, g, b, epoch := limitedBuildAt(t, alloc.StorageLimits{}, nodeapi.VersionGoldenRootHold)

		// AS ITS PROCESS IS REGISTERED, which a cordon does not hide: the ledger's placeable hosts are not asked.
		w := &fingerprintWire{}

		// A HOST THAT NAMES NO STORE IS DELIVERED NOTHING, as the plane answers it.
		if tc.store == "" {
			w.answer = func(nodeapi.CommandKind) (nodeapi.CommandResult, bool) {
				return nodeapi.CommandResult{Error: "registered on store \"\"; it was not delivered",
					Workspace: &nodeapi.WorkspaceResult{NotAttempted: true}}, true
			}
		}

		c := holdController(t, a, epoch, nodeapi.VersionGoldenRootHold, w)
		w.targets[netHost] = nodeplane.WorkspaceTarget{Node: netHost, Incarnation: "one", LedgerEpoch: epoch,
			Wire: nodeapi.VersionGoldenRootHold, Store: tc.store}

		if err := c.launchBuild(ctx, g, b); err != nil {
			t.Fatalf("%s: launchBuild: %v", name, err)
		}

		// ITS CHARGE GOES WITH A FAILED BUILD, or the host could never drain; one never delivered is asked again.
		if builder, err := a.WorkspaceCompute(ctx, b.ID); err != nil || builder.Phase != tc.phase {
			t.Errorf("%s: its builder is %s (%v), want %s", name, builder.Phase, err, tc.phase)
		}

		if got, err := a.Golden(ctx, g.ID); err != nil || got.State != tc.want || len(w.asked) != tc.asked {
			t.Errorf("%s: the golden is %s (%v) and its host was asked %d commands, want %s and %d", name, got.State,
				err, len(w.asked), tc.want, tc.asked)
		}
	}
}
