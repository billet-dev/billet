package app

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/workspace"
)

// THE CONTROLLER'S PLANE NAMES A TIER'S RUNNER GOLDEN IN A LAUNCH (#939), assembled the way the CLI
// assembles it: a published runner golden of the tier, on a Firecracker host at the wire that carries it
// and holding its copy under a fingerprint that is the golden's, is the one the host's launch names; and its
// node's report that it was stale reaches the set the controller gives its runner-goldens loop.
func TestTheControllersPlaneNamesATiersRunnerGolden(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dir := ledgertest.Dir(t)

	tier := config.Tier{Label: "t", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux, VCPU: 2,
		Memory: 8 * config.GiB, Image: "ubuntu-2404-x64", Trust: config.WorkloadTrusted, RunnerGroup: "trusted",
		Workflows: []string{"acme/api/.github/workflows/ci.yml@refs/heads/main"}, Start: config.StartSnapshot}

	cfg := &config.Config{
		Server: &config.ServerConfig{Listen: "127.0.0.1:0", IdentityDir: dir, MaxVCPU: 8, MaxMemory: 16 * config.GiB},
		Tiers:  []config.Tier{tier},
	}

	host := Host{ServerAccess: noIdentityAccess, AuthorityLock: noIdentityAccess,
		Ready: func() error { return nil }, Status: func(string) error { return nil }, Out: io.Discard}

	cp, err := OpenControlPlane(ctx, cfg, host, nil, ControlPlaneOptions{})
	if err != nil {
		t.Fatalf("OpenControlPlane: %v", err)
	}

	t.Cleanup(func() { _ = cp.Close() })

	ctl, err := cp.BecomeController(ctx, func() {})
	if err != nil {
		t.Fatalf("BecomeController: %v", err)
	}

	defer ctl.Close()

	adopted, err := ctl.AdoptAuthority(ctx)
	if err != nil {
		t.Fatal(err)
	}

	fleet, err := ctl.ForgetFleet(ctx)
	if err != nil {
		t.Fatal(err)
	}

	wire, err := ctl.ServeWire(ctx, fleet, adopted)
	if err != nil {
		t.Fatalf("ServeWire: %v", err)
	}

	defer wire.Stop()

	const (
		node, incarnation, store = "fc-1", "one", "ceph:fsid/pool"
		fingerprint              = "sha256:fingerprint"
	)

	plane := wire.Plane()
	if _, err := plane.Register(ctx, nodeapi.RegisterRequest{
		MinVersion: nodeapi.VersionRunnerGolden, Version: nodeapi.VersionRunnerGolden, Node: node,
		Provider: config.ProviderFirecracker, GuestOS: []config.GuestOS{config.GuestLinux},
		Deployment: cp.deployment, Incarnation: incarnation, VCPU: 8, Memory: 16 * config.GiB,
		Workspaces: &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: store},
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	target, ok := plane.WorkspaceTargetOf(node)
	if !ok {
		t.Fatal("the registered host is no workspace target")
	}

	// THE TIER'S GOLDEN, BUILT, CAPTURED AND PUBLISHED, its host's fingerprint for it recorded.
	a := cp.allocator

	g, _, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Kind: workspace.GoldenRunner, Tier: tier.Label, Image: tier.Image, VCPU: tier.VCPU, Memory: tier.Memory,
		RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	b, err := a.WorkspaceCompute(ctx, g.BuilderCompute)
	if err != nil {
		t.Fatal(err)
	}

	next, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, incarnation)
	if err == nil {
		next, err = a.MarkComputeRunning(ctx, b.ID, next)
	}

	if err == nil {
		err = a.RecordGoldenEvidence(ctx, b.ID, next, incarnation, cp.deployment, workspace.GoldenEvidence{
			Deployment: cp.deployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g1", Fingerprint: fingerprint,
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
		t.Fatalf("publish the golden: %v", err)
	}

	published, err := a.Golden(ctx, g.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.RecordNodeFingerprint(ctx, node, target.LedgerEpoch, published.FingerprintKey(),
		fingerprint); err != nil {
		t.Fatal(err)
	}

	lease := &alloc.Lease{ID: "l1", Tier: tier.Label, VCPU: 2, Memory: 8 * config.GiB, RequestedVCPU: 2,
		RequestedMemory: 8 * config.GiB, GuestOS: config.GuestLinux,
		Providers: []config.ProviderKind{config.ProviderFirecracker}, Epoch: 1, RequestID: 7}

	launchCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)

	launched := make(chan error, 1)

	go func() { launched <- plane.NewRunner().Launch(launchCtx, lease, dispatch.Job{RequestID: 7}) }()

	cmd, took, err := plane.Poll(ctx, node, incarnation)
	if err != nil || !took || cmd.Kind != nodeapi.CommandLaunch {
		t.Fatalf("the poll took %+v (took %v, err %v), want the launch", cmd, took, err)
	}

	if cmd.Golden == nil || cmd.Golden.ID != g.ID || cmd.Golden.Snapshot != published.Snapshot ||
		cmd.Golden.Evidence.Fingerprint != fingerprint {
		t.Fatalf("the launch named %+v, want golden %s", cmd.Golden, g.ID)
	}

	// ITS NODE'S REPORT THAT IT WAS STALE REACHES THE SET THE CONTROLLER KEEPS FOR ITS RUNNER-GOLDENS LOOP.
	if err := plane.Result(node, incarnation, nodeapi.CommandResult{ID: cmd.ID, OK: true,
		Start: &nodeapi.StartReport{Golden: g.ID, Cold: nodeapi.StartColdGoldenStale}}); err != nil {
		t.Fatalf("Result: %v", err)
	}

	select {
	case err := <-launched:
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the launch did not end once answered")
	}

	if !cp.staleRunnerGoldens.Reported(g.ID) {
		t.Fatalf("the controller's set holds no stale report of golden %s", g.ID)
	}
}
