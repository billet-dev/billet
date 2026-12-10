package alloc

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// forkingTier is a 2 vCPU tier starting its runners from a snapshot.
func forkingTier(label string) config.Tier {
	t := tier(label, 2, 4*config.GiB)
	t.Start = config.StartSnapshot

	return t
}

// newRunnerAllocator is the workspace allocator's host under a configuration whose tiers are small,
// which forks, cold, which does not, and pinned, which forks and is pinned to another host.
func newRunnerAllocator(t *testing.T) *Allocator {
	t.Helper()

	pinned := forkingTier("pinned")
	pinned.Node = "elsewhere"

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB},
		[]config.Tier{forkingTier("small"), tier("cold", 2, 4*config.GiB), pinned})

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore

	if _, err := a.RegisterNode(t.Context(), reg); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	return a
}

// runnerGoldenRequest is the request for tier label's golden, as its controller asks it.
func runnerGoldenRequest(label string) GoldenBuildRequest {
	return GoldenBuildRequest{
		Kind: workspace.GoldenRunner, Tier: label, Image: "ubuntu-2404-x64", VCPU: 2, Memory: 4 * config.GiB,
		RequestedBy: "test",
	}
}

// A RUNNER GOLDEN IS ITS TIER'S (#939), as the ledger's own configuration holds the tier: scoped by
// it, of its image and shape, and its builder placed where it could run; each thing that would make it
// another's is refused by its own rule, before anything is recorded.
func TestARunnerGoldenIsItsTiers(t *testing.T) {
	t.Parallel()

	a := newRunnerAllocator(t)

	g, b, err := a.RequestGoldenBuild(t.Context(), runnerGoldenRequest("small"))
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
		"no tier":               {func(r *GoldenBuildRequest) { r.Tier = "" }, "names a configured tier"},
		"a tier not configured": {func(r *GoldenBuildRequest) { r.Tier = "nope" }, "names a configured tier"},
		"a cold tier":           {func(r *GoldenBuildRequest) { r.Tier = "cold" }, "starts its runners cold"},
		"a scope":               {func(r *GoldenBuildRequest) { r.Scope = "acme/test" }, "names no repository"},
		"a repository id":       {func(r *GoldenBuildRequest) { r.RepositoryID = 7777 }, "names no repository"},
		"a declaration": {func(r *GoldenBuildRequest) { r.Application = "{}" },
			"no repository's declaration"},
		"a network": {func(r *GoldenBuildRequest) { r.Network = &workspace.Network{} },
			"declares no workspace's network"},
		"another image":  {func(r *GoldenBuildRequest) { r.Image = "another-image" }, "boots its image"},
		"another vcpu":   {func(r *GoldenBuildRequest) { r.VCPU = 4 }, "has its shape"},
		"another memory": {func(r *GoldenBuildRequest) { r.Memory = 8 * config.GiB }, "has its shape"},
		"another kind's tier": {func(r *GoldenBuildRequest) { r.Kind = workspace.GoldenBase },
			"only a runner golden is its tier's"},
	} {
		req := runnerGoldenRequest("small")
		tc.change(&req)

		if _, _, err := a.RequestGoldenBuild(t.Context(), req); !errors.Is(err, ErrWorkspaceRefused) ||
			!strings.Contains(err.Error(), tc.says) {
			t.Errorf("a runner golden with %s: %v, want refused saying %q", name, err, tc.says)
		}
	}
}

// A TIER THAT COULD NEVER FORK HAS NO GOLDEN, whatever the configuration says of its start: the ledger
// holds the tier to the rule config does, since an allocator may be given tiers that never came
// through Load.
func TestATierThatCouldNeverForkHasNoRunnerGolden(t *testing.T) {
	t.Parallel()

	sized := forkingTier("sized")
	sized.Disk = 80 * config.GiB

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, []config.Tier{sized})

	if _, _, err := a.RequestGoldenBuild(t.Context(), runnerGoldenRequest("sized")); !errors.Is(err,
		ErrWorkspaceRefused) || !strings.Contains(err.Error(), "could never fork") {
		t.Fatalf("a runner golden of a tier naming a disk: %v, want refused as one that could never fork", err)
	}
}

// A RUNNER GOLDEN'S BUILDER IS PLACED ONLY WHERE ITS TIER COULD RUN (#939): a tier pinned to another
// host has no room for its golden's build on this one, saying so, though this host builds goldens.
func TestARunnerGoldensBuilderIsPlacedWhereItsTierRuns(t *testing.T) {
	t.Parallel()

	a := newRunnerAllocator(t)

	if _, _, err := a.RequestGoldenBuild(t.Context(), runnerGoldenRequest("pinned")); !errors.Is(err,
		ErrNoCapacity) || !strings.Contains(err.Error(), "that tier pinned could run on") {
		t.Fatalf("a runner golden of a tier pinned elsewhere: %v, want no room where the tier runs", err)
	}

	// AND ITS COPIES ARE FETCHED BY THE SAME RULE: no host for the pinned tier, this one for the other.
	pinned := forkingTier("pinned")
	pinned.Node = "elsewhere"

	if nodes, err := a.TierNodes(t.Context(), pinned); err != nil || len(nodes) != 0 {
		t.Errorf("TierNodes of the pinned tier = %v, %v, want none", nodes, err)
	}

	if nodes, err := a.TierNodes(t.Context(), forkingTier("small")); err != nil ||
		!slices.Equal(nodes, []string{wsHost}) {
		t.Errorf("TierNodes of the tier = %v, %v, want %s", nodes, err, wsHost)
	}

	// THE UNPINNED TIER IS BUILT HERE: the pin alone kept the other off.
	if _, b, err := a.RequestGoldenBuild(t.Context(), runnerGoldenRequest("small")); err != nil || b.Node != wsHost {
		t.Fatalf("a runner golden of the unpinned tier: builder %+v, %v, want one on %s", b, err, wsHost)
	}
}
