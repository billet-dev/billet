package workspacectl

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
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

// A BASE GOLDEN'S BUILD IS HELD TO THE CONFIGURATION (#1588): an image server.workspaces
// names, a shape and a network within it, no repository and no declaration, each refused by
// its own rule.
func TestABaseGoldensBuildIsHeldToTheConfiguration(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, workspace.Network{})

	g := h.publishBase(t)
	if g.Kind != workspace.GoldenBase || g.Scope != workspace.BaseScope(netImage) {
		t.Fatalf("the base golden is %+v", g)
	}

	for name, tc := range map[string]struct {
		req  alloc.GoldenBuildRequest
		says string
	}{
		"an image not named": {alloc.GoldenBuildRequest{Image: "other@verified"}, "golden_images"},
		"a shape too large":  {alloc.GoldenBuildRequest{Image: netImage, VCPU: 64}, "vcpu"},
		"a repository":       {alloc.GoldenBuildRequest{Scope: netRepository, Image: netImage}, "names no repository"},
		"a declaration": {alloc.GoldenBuildRequest{Image: netImage,
			ApplicationDigest: "sha256:" + strings.Repeat("b", 64)}, "reads no declaration"},
		"a network wider than the configured": {alloc.GoldenBuildRequest{Image: netImage,
			Network: &workspace.Network{Allow: []string{"elsewhere.example"}}}, "default network"},
		"nobody asking": {alloc.GoldenBuildRequest{Image: netImage}, "who asked"},
	} {
		req := tc.req
		if req.VCPU == 0 {
			req.VCPU = 2
		}

		req.Memory = 4 * config.GiB
		if name != "nobody asking" {
			req.RequestedBy = "t"
		}

		if _, err := AdmitBaseGolden(h.cfg, req); !errors.Is(err, alloc.ErrWorkspaceRefused) ||
			!strings.Contains(strings.ToLower(err.Error()), tc.says) {
			t.Errorf("a base golden with %s: %v, want refused saying %q", name, err, tc.says)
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
		!strings.Contains(err.Error(), "server.workspaces.base_image") ||
		!strings.Contains(err.Error(), "billet ws golden request "+netRepository) {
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

	if _, err := h.create(t, "named-base", base.ID, nil); !errors.Is(err, ErrNoGolden) {
		t.Fatalf("a create naming the base golden by id: %v, want no golden", err)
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

// A BASE GOLDEN CARRYING A REPOSITORY'S ID IS NONE A CREATE STARTS FROM (#519), as the allocator holds
// a create to: an older base that may be used is chosen over a newer one so recorded, so the host
// choices, which choose by the same rule, judge the golden a create would start from.
func TestABaseGoldenCarryingARepositorysIDIsPassedOver(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, workspace.Network{})
	usable := h.publishBase(t)
	marked := h.publishBase(t)
	if err := h.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE goldens SET repository_id = 7777, published_at = '2099-01-01T00:00:00Z' WHERE id = '`+marked.ID+`'`)

		return err
	}); err != nil {
		t.Fatalf("record a base golden with a repository's id: %v", err)
	}
	h.cfg.BaseImage = netImage

	ws, err := h.create(t, "from-usable", "", nil)
	if err != nil || ws.GoldenID != usable.ID {
		t.Fatalf("the create started from %q, %v; want the base %s that may be used", ws.GoldenID, err, usable.ID)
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

// A SCHEDULED RUN ON A REPOSITORY WITH NO GOLDEN OF ITS OWN STARTS FROM THE BASE (#1588), as
// a create does: its proof chooses the base golden and carries the base image its create is
// admitted by.
func TestAScheduledRunWithNoGoldenStartsFromTheBase(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, workspace.Network{})
	base := h.publishBase(t)
	h.cfg.BaseImage = netImage

	start, err := h.req.ProveRun(t.Context(), RunProof{Owner: "octocat", Organisation: "acme",
		Repository: netRepository, OwnerID: 583231, OrganisationID: 9919, RepositoryID: netRepoID})
	if err != nil {
		t.Fatalf("ProveRun: %v", err)
	}

	if start.GoldenID != base.ID || start.BaseImage != netImage {
		t.Fatalf("the run is proved onto golden %s with base image %q, want the base golden %s and %q",
			start.GoldenID, start.BaseImage, base.ID, netImage)
	}
}
