package alloc

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// forkingTier is the workspace allocator's tier, starting its runners from a snapshot.
func forkingTier() config.Tier {
	t := tier("small", 2, 4*config.GiB)
	t.Start = config.StartSnapshot

	return t
}

// runnerGoldenRequest is the request for forkingTier's golden, as its controller asks it.
func runnerGoldenRequest() GoldenBuildRequest {
	t := forkingTier()

	return GoldenBuildRequest{
		Kind: workspace.GoldenRunner, Tier: &t, Image: t.ImageFor(config.ProviderFirecracker), VCPU: t.VCPU,
		Memory: t.Memory, RequestedBy: "test",
	}
}

// A RUNNER GOLDEN IS ITS TIER'S (#939): scoped by its tier, of the tier's image and shape, and its
// builder placed where the tier could run; each thing that would make it another's is refused by its
// own rule, before anything is recorded.
func TestARunnerGoldenIsItsTiers(t *testing.T) {
	t.Parallel()

	a, _ := newWorkspaceAllocator(t)

	g, b, err := a.RequestGoldenBuild(t.Context(), runnerGoldenRequest())
	if err != nil {
		t.Fatalf("RequestGoldenBuild of a runner golden: %v", err)
	}

	if g.Kind != workspace.GoldenRunner || g.Scope != "runner:small" || g.Image != "ubuntu-2404-x64" || g.VCPU != 2 ||
		g.Memory != 4*config.GiB || g.RepositoryID != 0 || g.Network != "" {
		t.Errorf("the runner golden is recorded %+v", g)
	}

	if b.Node != wsHost || b.Kind != workspace.KindGoldenBuild {
		t.Errorf("its builder is %+v, want a golden build on %s", b, wsHost)
	}

	for name, tc := range map[string]struct {
		change func(*GoldenBuildRequest)
		says   string
	}{
		"no tier": {func(r *GoldenBuildRequest) { r.Tier = nil }, "names its tier"},
		"a cold tier": {func(r *GoldenBuildRequest) {
			cold := *r.Tier
			cold.Start = config.StartCold
			r.Tier = &cold
		}, "starts its runners cold"},
		"a scope":         {func(r *GoldenBuildRequest) { r.Scope = "acme/test" }, "names no repository"},
		"a repository id": {func(r *GoldenBuildRequest) { r.RepositoryID = 7777 }, "names no repository"},
		"a declaration": {func(r *GoldenBuildRequest) { r.Application = "{}" },
			"no repository's declaration"},
		"a network": {func(r *GoldenBuildRequest) { r.Network = &workspace.Network{} },
			"declares no workspace's network"},
		"another image": {func(r *GoldenBuildRequest) { r.Image = "another-image" }, "boots its image"},
		"another shape": {func(r *GoldenBuildRequest) { r.VCPU = 4 }, "has its shape"},
		"another kind's tier": {func(r *GoldenBuildRequest) { r.Kind = workspace.GoldenBase },
			"only a runner golden is its tier's"},
	} {
		req := runnerGoldenRequest()
		tc.change(&req)

		if _, _, err := a.RequestGoldenBuild(t.Context(), req); !errors.Is(err, ErrWorkspaceRefused) ||
			!strings.Contains(err.Error(), tc.says) {
			t.Errorf("a runner golden with %s: %v, want refused saying %q", name, err, tc.says)
		}
	}
}

// A RUNNER GOLDEN'S BUILDER IS PLACED ONLY WHERE ITS TIER COULD RUN (#939): a tier pinned to another
// host has no room for its golden's build on this one, saying so, though this host builds goldens.
func TestARunnerGoldensBuilderIsPlacedWhereItsTierRuns(t *testing.T) {
	t.Parallel()

	a, _ := newWorkspaceAllocator(t)

	req := runnerGoldenRequest()
	pinned := *req.Tier
	pinned.Node = "elsewhere"
	req.Tier = &pinned

	if _, _, err := a.RequestGoldenBuild(t.Context(), req); !errors.Is(err, ErrNoCapacity) ||
		!strings.Contains(err.Error(), "that tier small could run on") {
		t.Fatalf("a runner golden of a tier pinned elsewhere: %v, want no room where the tier runs", err)
	}

	// AND ITS COPIES ARE FETCHED BY THE SAME RULE: no host for the pinned tier, this one for it unpinned.
	if nodes, err := a.TierNodes(t.Context(), pinned); err != nil || len(nodes) != 0 {
		t.Errorf("TierNodes of the pinned tier = %v, %v, want none", nodes, err)
	}

	if nodes, err := a.TierNodes(t.Context(), forkingTier()); err != nil || !slices.Equal(nodes, []string{wsHost}) {
		t.Errorf("TierNodes of the tier = %v, %v, want %s", nodes, err, wsHost)
	}

	// THE SAME TIER UNPINNED IS BUILT HERE: the pin alone kept it off.
	if _, b, err := a.RequestGoldenBuild(t.Context(), runnerGoldenRequest()); err != nil || b.Node != wsHost {
		t.Fatalf("a runner golden of the tier unpinned: builder %+v, %v, want one on %s", b, err, wsHost)
	}
}
