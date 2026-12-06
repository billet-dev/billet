package workspacectl

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// publishBase builds the deployment's base golden of netImage through the operator's
// admission and carries it through every step the controller takes until it is published,
// with its host's fingerprint recorded.
func (h *networkHarness) publishBase(t *testing.T) workspace.Golden {
	t.Helper()

	ctx := t.Context()

	admitted, err := AdmitBaseGolden(h.cfg, alloc.GoldenBuildRequest{
		Image: netImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("AdmitBaseGolden: %v", err)
	}

	g, b, err := h.a.RequestGoldenBuild(ctx, admitted)
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(ctx, b.ID, b.Epoch, netHolder)
	if err == nil {
		next, err = h.a.MarkComputeRunning(ctx, b.ID, next)
	}

	if err == nil {
		err = h.a.RecordGoldenEvidence(ctx, b.ID, next, netHolder, netDeployment, workspace.GoldenEvidence{
			Deployment: netDeployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g1", Fingerprint: netFingerprint,
			Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err == nil {
		err = h.a.MarkComputeGone(ctx, b.ID, next, workspace.ProofTeardownStopped, "")
	}

	if err == nil {
		err = h.a.PublishGolden(ctx, g.ID)
	}

	if err == nil {
		err = h.a.RecordNodeFingerprint(ctx, netHost, h.epoch, netImage, netFingerprint)
	}

	if err != nil {
		t.Fatalf("publish the base golden: %v", err)
	}

	got, err := h.a.Golden(ctx, g.ID)
	if err != nil {
		t.Fatalf("Golden: %v", err)
	}

	return got
}

// A BASE GOLDEN'S BUILD ASKS GITHUB NOTHING AND IS HELD TO THE CONFIGURATION (#1588): an image
// server.workspaces names, a shape within it, no repository.
func TestABaseGoldensBuildIsHeldToTheConfiguration(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, workspace.Network{})

	g := h.publishBase(t)
	if g.Kind != workspace.GoldenBase || g.Scope != workspace.BaseScope(netImage) {
		t.Fatalf("the base golden is %+v", g)
	}

	if n := h.access.resolved.Load() + h.access.read.Load(); n != 0 {
		t.Errorf("a base golden's build asked GitHub %d times", n)
	}

	for name, req := range map[string]alloc.GoldenBuildRequest{
		"an image not named": {Image: "other@verified", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "t"},
		"a shape too large":  {Image: netImage, VCPU: 64, Memory: 4 * config.GiB, RequestedBy: "t"},
		"a repository":       {Scope: netRepository, Image: netImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "t"},
		"nobody asking":      {Image: netImage, VCPU: 2, Memory: 4 * config.GiB},
	} {
		if _, err := AdmitBaseGolden(h.cfg, req); !errors.Is(err, alloc.ErrWorkspaceRefused) {
			t.Errorf("a base golden with %s was admitted: %v", name, err)
		}
	}
}

// A REPOSITORY WITH NO GOLDEN OF ITS OWN STARTS FROM THE BASE THE CONFIGURATION NAMES (#1588),
// and one with its own always from its own: with no base named, a create is refused naming how
// either is built; with the base named, it is the base's; once the repository's own is
// published, it is its own; and a create naming a golden by id never reaches the base.
func TestARepositoryWithNoGoldenStartsFromTheBase(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, workspace.Network{})
	base := h.publishBase(t)

	_, err := h.create(t, "nothing-yet", "", nil)
	if !errors.Is(err, ErrNoGolden) || !strings.Contains(err.Error(), "--base") ||
		!strings.Contains(err.Error(), "server.workspaces.base_image") {
		t.Fatalf("a create with no golden and no base named: %v", err)
	}

	h.cfg.BaseImage = netImage

	ws, err := h.create(t, "from-base", "", nil)
	if err != nil {
		t.Fatalf("a create with the base named: %v", err)
	}

	if ws.GoldenID != base.ID {
		t.Fatalf("the workspace started from %s, not the base golden %s", ws.GoldenID, base.ID)
	}

	if _, err := h.create(t, "named-base", base.ID, nil); err == nil {
		t.Fatal("a create naming the base golden by id was admitted")
	}

	own := h.publish(t, nil)

	ws, err = h.create(t, "from-own", "", nil)
	if err != nil {
		t.Fatalf("a create with the repository's own golden: %v", err)
	}

	if ws.GoldenID != own.ID {
		t.Fatalf("the workspace started from %s, not the repository's own %s", ws.GoldenID, own.ID)
	}
}

// WITH THE BASE NAMED AND NONE OF ITS IMAGE PUBLISHED, a create is refused naming the command
// that builds it.
func TestABaseNamedButNotBuiltIsSaid(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, workspace.Network{})
	h.cfg.BaseImage = netImage

	_, err := h.create(t, "nothing-built", "", nil)
	if !errors.Is(err, ErrNoGolden) || !strings.Contains(err.Error(), "goldens build --base --image "+netImage) {
		t.Fatalf("a create with the base named and none built: %v", err)
	}
}
