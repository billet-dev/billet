package alloc

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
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
	reg.WireMax, reg.WireVersion = RunnerGoldenWireVersion, RunnerGoldenWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	// AN UNTRUSTED TIER'S HOST SAYS ITS GUEST-DISKS RULES HOLD, at a wire that carries them (#1761).
	reg.GuestDisks = config.GuestDisksHolds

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

// A TIER THAT COULD NEVER FORK HAS NO RUNNER GOLDEN (#939): one starting from a snapshot that config
// refuses, here beside a terminal a fork could never open, is refused as such before anything is
// recorded.
func TestATierThatCouldNeverForkHasNoRunnerGolden(t *testing.T) {
	t.Parallel()

	attach := forkingTier("attach")
	attach.Trust, attach.RunnerGroup = config.WorkloadTrusted, "trusted"
	attach.Workflows = []string{"acme/api/.github/workflows/ci.yml@refs/heads/main"}
	attach.Debug = &config.TierDebug{Attach: true}

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, []config.Tier{attach})

	if _, _, err := a.RequestGoldenBuild(t.Context(), runnerGoldenRequest("attach")); !errors.Is(err,
		ErrWorkspaceRefused) || !strings.Contains(err.Error(), "could never fork") {
		t.Fatalf("a runner golden of a tier beside debug.attach: %v, want refused as one that could never fork", err)
	}
}

// A RUNNER GOLDEN OF A TIER NAMING A DISK IS BUILT AT IT (#1895): recorded with its root's size, its
// builder placed only on a host at the wire that builds at it, and a request at another size, a negative
// one, or a disk on any other kind of golden refused before anything is recorded.
func TestARunnerGoldenOfATierNamingADiskIsBuiltAtIt(t *testing.T) {
	t.Parallel()

	sized := forkingTier("sized")
	sized.Disk = 80 * config.GiB

	newAt := func(wire int) *Allocator {
		a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, []config.Tier{sized})

		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = wire, wire
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
		// AN UNTRUSTED TIER'S HOST SAYS ITS GUEST-DISKS RULES HOLD, at a wire that carries them (#1761).
		reg.GuestDisks = config.GuestDisksHolds

		if _, err := a.RegisterNode(t.Context(), reg); err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}

		return a
	}

	req := runnerGoldenRequest("sized")
	req.Disk = sized.Disk

	// A HOST BELOW THE WIRE THAT BUILDS AT A DISK IS NO BUILDER OF IT.
	if _, _, err := newAt(DiskGoldenWireVersion-1).RequestGoldenBuild(t.Context(), req); !errors.Is(err,
		ErrNoCapacity) || !strings.Contains(err.Error(), fmt.Sprintf("at wire %d or newer", DiskGoldenWireVersion)) {
		t.Fatalf("a disk's build on a host below wire %d: %v, want no host for it", DiskGoldenWireVersion, err)
	}

	// NOR IS ONE BELOW THE WIRE THAT RESTORES A RUNNER GOLDEN A BUILDER OF ANY (#2397).
	unsized := newRunnerAllocator(t)

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = RunnerGoldenWireVersion-1, RunnerGoldenWireVersion-1
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.GuestDisks = config.GuestDisksHolds

	if _, err := unsized.RegisterNode(t.Context(), reg); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if _, _, err := unsized.RequestGoldenBuild(t.Context(), runnerGoldenRequest("small")); !errors.Is(err,
		ErrNoCapacity) || !strings.Contains(err.Error(), fmt.Sprintf("at wire %d or newer", RunnerGoldenWireVersion)) {
		t.Errorf("a runner golden's build on a host below wire %d: %v, want no host for it", RunnerGoldenWireVersion, err)
	}

	a := newAt(DiskGoldenWireVersion)

	for name, mutate := range map[string]func(*GoldenBuildRequest){
		"another size": func(r *GoldenBuildRequest) { r.Disk = 40 * config.GiB },
		"none":         func(r *GoldenBuildRequest) { r.Disk = 0 },
	} {
		bad := req
		mutate(&bad)

		if _, _, err := a.RequestGoldenBuild(t.Context(), bad); !errors.Is(err, ErrWorkspaceRefused) ||
			!strings.Contains(err.Error(), "is built at its disk") {
			t.Errorf("a runner golden of tier sized at %s: %v, want refused as not its tier's disk", name, err)
		}
	}

	g, _, err := a.RequestGoldenBuild(t.Context(), req)
	if err != nil {
		t.Fatalf("RequestGoldenBuild at the tier's disk: %v", err)
	}

	if g.RootDisk != sized.Disk {
		t.Fatalf("the golden answered a root of %s, want %s", g.RootDisk, sized.Disk)
	}

	read, err := a.Golden(t.Context(), g.ID)
	if err != nil || read.RootDisk != sized.Disk {
		t.Fatalf("the ledger holds a root of %s (%v), want %s", read.RootDisk, err, sized.Disk)
	}

	base := GoldenBuildRequest{Kind: workspace.GoldenBase, Image: "ubuntu-2404-x64", VCPU: 2,
		Memory: 4 * config.GiB, Disk: 80 * config.GiB, RequestedBy: "test"}
	if _, _, err := a.RequestGoldenBuild(t.Context(), base); !errors.Is(err, ErrWorkspaceRefused) ||
		!strings.Contains(err.Error(), "only a runner golden is built at a root size") {
		t.Fatalf("a base golden at a disk of its own: %v, want refused as no runner golden", err)
	}

	base.Disk = -1
	if _, _, err := a.RequestGoldenBuild(t.Context(), base); !errors.Is(err, ErrWorkspaceRefused) ||
		!strings.Contains(err.Error(), "root size cannot be") {
		t.Fatalf("a golden at a negative root size: %v, want refused as one", err)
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

// A HOST THAT STARTS EVERY RUNNER COLD IS GIVEN NO RUNNER GOLDEN (#2498): none is built on it, saying what it lacks,
// or copied to it, while its runners and its workspaces' goldens stay as they were; and a registration that says it no
// more is believed.
func TestAHostThatStartsRunnersColdIsGivenNoRunnerGolden(t *testing.T) {
	t.Parallel()

	a := newRunnerAllocator(t)
	small := forkingTier("small")

	register := func(cold bool) {
		t.Helper()

		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = RunnerGoldenWireVersion, RunnerGoldenWireVersion
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
		reg.GuestDisks, reg.ColdRunners = config.GuestDisksHolds, cold

		if _, err := a.RegisterNode(t.Context(), reg); err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}

		if got, err := a.StartsRunnersCold(t.Context(), wsHost); err != nil || got != cold {
			t.Fatalf("StartsRunnersCold = %t, %v, want %t", got, err, cold)
		}
	}

	// ONE NEVER REGISTERED IS TAKEN TO, a cold start being always safe.
	if cold, err := a.StartsRunnersCold(t.Context(), "never-registered"); err != nil || !cold {
		t.Fatalf("StartsRunnersCold of a host never registered = %t, %v, want true", cold, err)
	}

	register(true)

	if _, _, err := a.RequestGoldenBuild(t.Context(), runnerGoldenRequest("small")); !errors.Is(err, ErrNoCapacity) ||
		!strings.Contains(err.Error(), "node.firecracker.workspace_network") {
		t.Fatalf("a runner golden with only a host that starts runners cold: %v, want no room, naming what it needs", err)
	}

	if nodes, err := a.TierNodes(t.Context(), small); err != nil || len(nodes) != 0 {
		t.Errorf("TierNodes = %v, %v, want none on a host that starts runners cold", nodes, err)
	}

	// ANOTHER GOLDEN IS BUILT THERE STILL: only a tier's runners are started cold.
	if _, b, err := a.RequestGoldenBuild(t.Context(), GoldenBuildRequest{Kind: workspace.GoldenBase, Image: "ubuntu-2404-x64", VCPU: 2,
		Memory: 4 * config.GiB, RequestedBy: "test"}); err != nil || b.Node != wsHost {
		t.Errorf("a base golden: builder %+v, %v, want one on %s", b, err, wsHost)
	}

	register(false)

	if _, b, err := a.RequestGoldenBuild(t.Context(), runnerGoldenRequest("small")); err != nil || b.Node != wsHost {
		t.Fatalf("a runner golden once the host restores runners: builder %+v, %v, want one on %s", b, err, wsHost)
	}
}
