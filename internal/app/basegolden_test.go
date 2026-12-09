package app

import (
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// baseController is a controller over a fresh ledger whose one host speaks this build's wire,
// under a configuration naming "img@g1" the deployment's base image (#1588), whose owners GitHub
// grants a token, on a clock the test moves; and that grant, which counts what it minted.
func baseController(t *testing.T) (*workspacectl.Controller, *alloc.Allocator, *scriptedWire, *tokenAccess) {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	epoch, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: ctlNode, Provider: config.ProviderFirecracker, VCPU: 16, Memory: 64 * config.GiB,
		WireMin: nodeapi.MinVersion, WireMax: nodeapi.Version, WireVersion: nodeapi.Version,
		RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: ctlStore, SuspendsWorkspaces: true,
	})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	wire := &scriptedWire{epoch: epoch, incarnation: "inc-1", found: true, running: true}

	clock := &tokenClock{t: time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)}
	access := &tokenAccess{clock: clock}
	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img@g1"}, BaseImage: "img@g1",
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}

	ctl, err := workspacectl.New(a, wire, cfg, ctlDeployment, nil,
		workspacectl.WithInterval(time.Hour, time.Nanosecond), workspacectl.WithWriteAccess(access),
		workspacectl.WithGenerationKeys(fixedGenerationKeys{}), workspacectl.WithClock(clock.now))
	if err != nil {
		t.Fatalf("workspacectl.New: %v", err)
	}

	return ctl, a, wire, access
}

// publishedGolden records a golden of req through its capture and lets the controller publish
// it and fingerprint its host.
func publishedGolden(t *testing.T, ctl *workspacectl.Controller, a *alloc.Allocator,
	req alloc.GoldenBuildRequest,
) workspace.Golden {
	t.Helper()

	ctx := t.Context()

	g, b, err := a.RequestGoldenBuild(ctx, req)
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, "inc-1")
	if err == nil {
		epoch, err = a.MarkComputeRunning(ctx, b.ID, epoch)
	}

	if err == nil {
		err = a.RecordGoldenEvidence(ctx, b.ID, epoch, "inc-1", ctlDeployment, workspace.GoldenEvidence{
			Deployment: ctlDeployment, Builder: b.ID, Scope: g.Scope, Disk: "golden-" + b.ID + "@g1",
			Fingerprint: "sha256:fp", Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err != nil {
		t.Fatalf("capture the golden: %v", err)
	}

	passes(t, ctl, 3)

	return g
}

// launchOf is the last launch asked for ws, and its dispatch's floor.
func (w *scriptedWire) launchOf(ws string) (*nodeapi.WorkspaceCommand, int) {
	w.mu.Lock()
	defer w.mu.Unlock()

	for i := len(w.asked) - 1; i >= 0; i-- {
		if c := w.asked[i]; c.Kind == nodeapi.CommandWorkspaceLaunch && c.Workspace.Workspace == ws {
			return c.Workspace, w.askedFloors[i]
		}
	}

	return nil, 0
}

// A CREATE FROM THE DEPLOYMENT'S BASE GOLDEN ASKS ITS GUEST TO RUN ITS REPOSITORY'S SETUP WITH
// ITS CLONE, AT THE WIRE THAT CARRIES IT (#1588), and a create from a repository's own golden
// never does.
func TestALaunchFromTheBaseAsksItsSetup(t *testing.T) {
	t.Parallel()

	ctl, a, wire, _ := baseController(t)
	ctx := t.Context()

	publishedGolden(t, ctl, a, alloc.GoldenBuildRequest{Kind: workspace.GoldenBase, Image: "img@g1", VCPU: 2,
		Memory: 4 * config.GiB, RequestedBy: "test"})

	fromBase, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "from-base", By: "test"})
	if err != nil {
		t.Fatalf("a create on a repository with no golden of its own: %v", err)
	}

	passes(t, ctl, 3)

	launch, floor := wire.launchOf(fromBase.ID)
	switch {
	case launch == nil || launch.Clone == nil:
		t.Fatalf("the create from the base was launched %+v, want a clone", launch)
	case !launch.Clone.Setup:
		t.Fatal("the create from the base did not ask its setup")
	case floor < nodeapi.VersionWorkspaceSetup:
		t.Fatalf("the create from the base was dispatched at floor %d, below the setup's wire %d", floor,
			nodeapi.VersionWorkspaceSetup)
	}

	own := publishedGolden(t, ctl, a, alloc.GoldenBuildRequest{Scope: "acme/web", RepositoryID: 7777, Image: "img@g1",
		VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test"})

	fromOwn, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "from-own", By: "test"})
	if err != nil {
		t.Fatalf("a create on a repository with its own golden: %v", err)
	}

	if fromOwn.GoldenID != own.ID {
		t.Fatalf("the create started from %s, not the repository's own %s", fromOwn.GoldenID, own.ID)
	}

	passes(t, ctl, 3)

	if launch, _ := wire.launchOf(fromOwn.ID); launch == nil || launch.Clone == nil || launch.Clone.Setup {
		t.Fatalf("the create from the repository's own golden was launched %+v, want a clone and no setup", launch)
	}
}

// A CREATE FROM THE BASE WAITS FOR ITS HOST'S PROCESS TO RUN ITS SETUP (#1588): placed at the
// setup's wire, its host's process found below it at its start (a rollback since) is asked
// nothing and minted nothing for, and the start goes ahead once a process at the wire is back.
func TestACreateFromTheBaseWaitsForItsSetupsWire(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access := baseController(t)

	publishedGolden(t, ctl, a, alloc.GoldenBuildRequest{Kind: workspace.GoldenBase, Image: "img@g1", VCPU: 2,
		Memory: 4 * config.GiB, RequestedBy: "test"})

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionWorkspaceSetup - 1}
	wire.mu.Unlock()

	access.mu.Lock()
	minted := access.minted
	access.mu.Unlock()

	ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "from-base", By: "test"})
	if err != nil {
		t.Fatalf("a create on a repository with no golden of its own: %v", err)
	}

	passes(t, ctl, 3)

	access.mu.Lock()
	mintedBelow := access.minted - minted
	access.mu.Unlock()

	if launch, _ := wire.launchOf(ws.ID); launch != nil || mintedBelow != 0 {
		t.Fatalf("below the setup's wire the create was launched %+v and %d tokens minted, want neither",
			launch, mintedBelow)
	}

	wire.mu.Lock()
	wire.wires = nil
	wire.mu.Unlock()

	passes(t, ctl, 3)

	if launch, _ := wire.launchOf(ws.ID); launch == nil || launch.Clone == nil || !launch.Clone.Setup {
		t.Fatalf("at the setup's wire the create was launched %+v, want one asking its setup", launch)
	}
}
