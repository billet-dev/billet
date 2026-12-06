package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// publishedBaseGolden builds, captures, records and publishes the deployment's base golden of
// wsImage through every step the controller takes, as publishedGolden does a repository's.
func publishedBaseGolden(t *testing.T, a *Allocator, nodeEpoch int64) workspace.Golden {
	t.Helper()

	ctx := t.Context()

	g, b, err := a.RequestGoldenBuild(ctx, GoldenBuildRequest{
		Kind: workspace.GoldenBase, Image: wsImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, wsHolder)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if epoch, err = a.MarkComputeRunning(ctx, b.ID, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	if err := a.RecordGoldenEvidence(ctx, b.ID, epoch, wsHolder, wsDeployment, evidenceFor(g, b.ID)); err != nil {
		t.Fatalf("RecordGoldenEvidence: %v", err)
	}

	if err := a.MarkComputeGone(ctx, b.ID, epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if err := a.PublishGolden(ctx, g.ID); err != nil {
		t.Fatalf("PublishGolden: %v", err)
	}

	if err := a.RecordNodeFingerprint(ctx, wsHost, nodeEpoch, wsImage, wsFingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}

	got, err := a.Golden(ctx, g.ID)
	if err != nil {
		t.Fatalf("Golden: %v", err)
	}

	return got
}

// A BASE GOLDEN IS NO REPOSITORY'S (#1588): its scope is its image's, it names no repository
// and is built from no declaration, and anything else is refused before it is recorded.
func TestABaseGoldenIsNoRepositorys(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)

	g := publishedBaseGolden(t, a, epoch)
	if g.Kind != workspace.GoldenBase || g.Scope != workspace.BaseScope(wsImage) || g.RepositoryID != 0 {
		t.Fatalf("the base golden is recorded %+v", g)
	}

	for name, req := range map[string]GoldenBuildRequest{
		"a scope":         {Scope: "acme/test"},
		"a repository id": {RepositoryID: 7777},
		"a declaration":   {Application: "{}", ApplicationCommit: strings.Repeat("a", 40)},
	} {
		req.Kind, req.Image, req.VCPU, req.Memory, req.RequestedBy = workspace.GoldenBase, wsImage, 2, 4*config.GiB, "t"

		if _, _, err := a.RequestGoldenBuild(t.Context(), req); !errors.Is(err, ErrWorkspaceRefused) {
			t.Errorf("a base golden with %s was not refused: %v", name, err)
		}
	}
}

// A CREATE STARTS FROM THE BASE GOLDEN ONLY OF THE IMAGE THE CONFIGURATION NAMES, ON A HOST AT
// THE WIRE THAT ASKS ITS SETUP (#1588): with none named, or another, it is refused; on a host
// below the wire there is no room, saying the wire; at it, a workspace of any repository is
// recorded from it.
func TestACreateStartsFromTheBaseGoldenTheConfigurationNames(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	base := publishedBaseGolden(t, a, epoch)

	create := func(baseImage string) error {
		_, _, err := a.CreateWorkspace(t.Context(), CreateRequest{
			Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 8888,
			Repository: "acme/other", Name: "from-base", GoldenID: base.ID, CreatedBy: "test", BaseImage: baseImage,
		})

		return err
	}

	if err := create(""); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "base_image") {
		t.Fatalf("a create from the base golden with no base image named: %v", err)
	}

	if err := create("another-image"); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("a create from the base golden of an image not named: %v", err)
	}

	err := create(wsImage)
	if !errors.Is(err, ErrNoCapacity) || !strings.Contains(err.Error(), "at wire 94 or newer") {
		t.Fatalf("a create from the base golden on a host below the setup's wire: %v", err)
	}

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = BaseWorkspaceWireVersion, BaseWorkspaceWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces = true

	again, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if err := a.RecordNodeFingerprint(t.Context(), wsHost, again, wsImage, wsFingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}

	if err := create(wsImage); err != nil {
		t.Fatalf("a create from the base golden on a host at the setup's wire: %v", err)
	}
}

// A REPOSITORY'S GOLDEN IS NEVER ADMITTED FOR ANOTHER REPOSITORY, base image or not: the base's
// admission is the base golden's alone.
func TestARepositorysGoldenStaysItsOwn(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	_, _, err := a.CreateWorkspace(t.Context(), CreateRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 8888,
		Repository: "acme/other", Name: "not-yours", GoldenID: g.ID, CreatedBy: "test", BaseImage: wsImage,
	})
	if !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("a repository's golden was admitted for another: %v", err)
	}
}
