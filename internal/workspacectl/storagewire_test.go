package workspacectl

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/workspace"
)

// limitedBuild is a repository golden's build placed under limits on netHost, registered at the wire below
// the one that holds a build's root (#516 stage 4c), with its builder.
func limitedBuild(t *testing.T, limits alloc.StorageLimits) (*alloc.Allocator, workspace.Golden, workspace.Compute,
	int64,
) {
	t.Helper()

	return limitedBuildAt(t, limits, nodeapi.VersionGoldenRootHold-1)
}

// limitedBuildAt is limitedBuild on netHost registered at wire, as the process "one".
func limitedBuildAt(t *testing.T, limits alloc.StorageLimits, wire int) (*alloc.Allocator, workspace.Golden,
	workspace.Compute, int64,
) {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, nil,
		alloc.WithStorageLimits(limits))
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	epoch, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: netHost, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB,
		RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: netStore, Incarnation: "one",
		WireMin: 12, WireMax: wire, WireVersion: wire,
	})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	g, b, err := a.RequestGoldenBuild(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/app", RepositoryID: 7777, Image: netImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	return a, g, b, epoch
}

// UNDER A STORAGE LIMIT A BUILD ALREADY RUNNING ON A PROCESS BELOW THE WIRE ITS CAPTURE READS ITS DISK AT
// IS FAILED, SAYING SO, RATHER THAN ASKED FOR EVER (#516): placed before its limit was set, or before its
// controller was upgraded, its capture would be refused by the plane's fence on every pass; nothing is
// sent it. One at the wire is captured, fenced to it.
func TestUnderAStorageLimitARunningBuildBelowTheWireIsFailed(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	for _, tc := range []struct {
		name   string
		wire   int
		failed bool
	}{
		{"below the wire", nodeapi.VersionRootBytes - 1, true},
		{"at the wire", nodeapi.VersionRootBytes, false},
	} {
		a, g, b, epoch := limitedBuild(t, alloc.StorageLimits{Deployment: int64(config.TiB)})

		next, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, "one")
		if err == nil {
			_, err = a.MarkComputeRunning(ctx, b.ID, next)
		}

		if err != nil {
			t.Fatalf("%s: run the builder: %v", tc.name, err)
		}

		wire := &fingerprintWire{targets: map[string]nodeplane.WorkspaceTarget{
			netHost: {Node: netHost, Incarnation: "one", LedgerEpoch: epoch, Wire: tc.wire},
		}}

		c, err := New(a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
			slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}

		// AT THE WIRE THE FAKE ANSWERS THE CAPTURE WITH NOTHING, which the pass says; what it sent is the
		// assertion. Below it nothing is sent, and failing the golden must not fail.
		if err := c.build(ctx, g); tc.failed && err != nil {
			t.Fatalf("%s: build: %v", tc.name, err)
		}

		got, err := a.Golden(ctx, g.ID)
		if err != nil {
			t.Fatal(err)
		}

		wire.mu.Lock()
		asked := append([]fingerprintAsk(nil), wire.asked...)
		wire.mu.Unlock()

		if tc.failed {
			if got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, "reads its disk") || len(asked) != 0 {
				t.Errorf("%s: the golden is %s (%q), and the host was sent %+v; want it failed saying why, nothing "+
					"sent", tc.name, got.State, got.Detail, asked)
			}

			continue
		}

		if got.State == workspace.GoldenFailed || len(asked) != 1 || asked[0].kind != nodeapi.CommandGoldenCapture ||
			asked[0].fence.MinWire != nodeapi.VersionRootBytes {
			t.Errorf("%s: the golden is %s, and the host was sent %+v; want one capture fenced to wire %d", tc.name,
				got.State, asked, nodeapi.VersionRootBytes)
		}
	}
}

// UNDER A STORAGE LIMIT A REPOSITORY'S BUILD IS LAUNCHED ONLY WHERE ITS CAPTURE READS ITS DISK (#516), as
// it was placed: a process at the wire is sent it fenced to that wire, and one that replaced it below the
// wire fails it, saying so, and is sent nothing.
func TestUnderAStorageLimitABuildIsLaunchedOnlyWhereItsDiskIsRead(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	for _, tc := range []struct {
		name   string
		limits alloc.StorageLimits
		wire   int
		fence  int
		failed bool
	}{
		{"under a limit at the wire", alloc.StorageLimits{Deployment: int64(config.TiB)}, nodeapi.VersionRootBytes,
			nodeapi.VersionRootBytes, false},
		{"under a limit below the wire", alloc.StorageLimits{Deployment: int64(config.TiB)},
			nodeapi.VersionRootBytes - 1, 0, true},
		{"with no limit below the wire", alloc.StorageLimits{}, nodeapi.VersionRootBytes - 1, 0, false},
	} {
		a, g, b, epoch := limitedBuild(t, tc.limits)

		wire := &fingerprintWire{targets: map[string]nodeplane.WorkspaceTarget{
			netHost: {Node: netHost, Incarnation: "one", LedgerEpoch: epoch, Wire: tc.wire},
		}}

		c, err := New(a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
			slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}

		if err := c.launchBuild(ctx, g, b); err != nil {
			t.Fatalf("%s: launchBuild: %v", tc.name, err)
		}

		got, err := a.Golden(ctx, g.ID)
		if err != nil {
			t.Fatal(err)
		}

		wire.mu.Lock()
		asked := append([]fingerprintAsk(nil), wire.asked...)
		wire.mu.Unlock()

		if tc.failed {
			if got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, "reads its disk") || len(asked) != 0 {
				t.Errorf("%s: the golden is %s (%q), and the host was sent %+v; want it failed saying why, "+
					"nothing sent", tc.name, got.State, got.Detail, asked)
			}

			continue
		}

		if got.State == workspace.GoldenFailed || len(asked) != 1 || asked[0].kind != nodeapi.CommandGoldenBuild ||
			asked[0].fence.MinWire != tc.fence {
			t.Errorf("%s: the golden is %s, and the host was sent %+v; want one build fenced to wire %d", tc.name,
				got.State, asked, tc.fence)
		}
	}
}

// A FIND OF A GOLDEN'S BUILDER RECORDS ITS ROOT AS THE GOLDEN'S DISK (#516), as one of a workspace of it
// does: its root becomes the golden's disk, and the build's own find may be the only one before its
// capture. A browser session's VMM, of another kind, records nothing.
func TestAFindOfAGoldensBuilderRecordsItsDisk(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, g, b, epoch := limitedBuild(t, alloc.StorageLimits{})

	wire := &fingerprintWire{targets: map[string]nodeplane.WorkspaceTarget{
		netHost: {Node: netHost, Incarnation: "one", LedgerEpoch: epoch, Wire: nodeapi.Version},
	}}

	c, err := New(a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	const size = int64(8) << 30

	other := b
	other.Kind = workspace.KindBrowserSession

	c.foundRoot(ctx, other, size)

	if got, err := a.Golden(ctx, g.ID); err != nil || got.DiskBytes != 0 {
		t.Fatalf("a find of another kind of VMM recorded the golden's disk at %d (%v)", got.DiskBytes, err)
	}

	c.foundRoot(ctx, b, size)

	if got, err := a.Golden(ctx, g.ID); err != nil || got.DiskBytes != size {
		t.Errorf("a find of the golden's builder recorded its disk at %d (%v), want %d", got.DiskBytes, err, size)
	}
}
