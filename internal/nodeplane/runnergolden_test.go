package nodeplane

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// runnerStore is the store the runner goldens these tests name are in.
const runnerStore = "ceph:a/pool"

// launchedCommand launches a lease of tier on a plane with opts, to node n1 registered with provider
// at version, and answers the command the node polled.
func launchedCommand(t *testing.T, tier config.Tier, provider config.ProviderKind, version int,
	opts ...Option,
) nodeapi.Command {
	t.Helper()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute,
		append([]Option{WithTierCatalog([]config.Tier{tier}), WithCommandTimeout(5 * time.Second)}, opts...)...)

	if _, err := p.Register(t.Context(), nodeapi.RegisterRequest{
		MinVersion: version, Version: version, Node: "n1", Provider: provider,
		GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment, Incarnation: "i1", VCPU: 8,
		Memory: 32 * config.GiB, Workspaces: &nodeapi.WorkspaceCapability{Store: runnerStore},
	}); err != nil {
		t.Fatalf("register at wire %d: %v", version, err)
	}

	// THE LEASE'S ESCROWED SHAPE, OTHER THAN ITS CHARGED SHAPE AND THE TIER'S, so a reader asked at either
	// of those is told apart.
	lease := testLease()
	lease.Providers = []config.ProviderKind{provider}
	lease.RequestedVCPU, lease.RequestedMemory = 4, 12*config.GiB

	launchCtx, cancel := context.WithCancel(t.Context())
	launched := make(chan error, 1)

	go func() { launched <- p.NewRunner().Launch(launchCtx, lease, dispatch.Job{RequestID: 7}) }()

	t.Cleanup(func() {
		cancel()

		select {
		case <-launched:
		case <-time.After(10 * time.Second):
			t.Error("the launch did not end once cancelled")
		}
	})

	cmd, took, err := p.Poll(t.Context(), "n1", "i1")
	if err != nil || !took || cmd.Kind != nodeapi.CommandLaunch {
		t.Fatalf("at wire %d the poll took %+v (took %v, err %v), want the launch", version, cmd, took, err)
	}

	return cmd
}

// forkingTier is a trusted Firecracker tier that starts from a snapshot.
func forkingTier() config.Tier {
	tier := testTier()
	tier.Provider = config.ProviderFirecracker
	tier.Start = config.StartSnapshot
	tier.Trust = config.WorkloadTrusted

	return tier
}

// A LAUNCH NAMES ITS RUNNER GOLDEN ONLY TO A FIRECRACKER HOST AT VersionRunnerGolden, of a tier that
// starts from a snapshot, as the plane's reader answers it for that tier and host; an older node, a tier
// that starts cold, another backend or a read that failed names none, and the runner boots cold.
// LITERAL VERSIONS, so moving the constant cannot move the boundary.
func TestALaunchNamesItsRunnerGoldenOnlyToAHostThatKnowsTheField(t *testing.T) {
	t.Parallel()

	golden := &nodeapi.RunnerGolden{ID: "golden-1", Snapshot: "snap"}

	type asked struct {
		tier, node string
		vcpu       int
		memory     config.ByteSize
	}

	var got []asked

	reader := func(_ context.Context, tier config.Tier, node string, vcpu int, memory config.ByteSize) (
		*nodeapi.RunnerGolden, string, error,
	) {
		got = append(got, asked{tier.Label, node, vcpu, memory})

		return golden, runnerStore, nil
	}

	cmd := launchedCommand(t, forkingTier(), config.ProviderFirecracker, 114, WithRunnerGoldens(reader))
	if cmd.Golden == nil || cmd.Golden.ID != "golden-1" {
		t.Fatalf("a Firecracker host at wire 114 was named %+v, want golden-1", cmd.Golden)
	}

	if len(got) != 1 || got[0] != (asked{"billet-2vcpu", "n1", 4, 12 * config.GiB}) {
		t.Fatalf("the reader was asked %+v, want the tier billet-2vcpu on n1 at the lease's shape", got)
	}

	if cmd := launchedCommand(t, forkingTier(), config.ProviderFirecracker, 113,
		WithRunnerGoldens(reader)); cmd.Golden != nil {
		t.Errorf("a host at wire 113 was named %+v", cmd.Golden)
	}

	cold := forkingTier()
	cold.Start = config.StartCold

	if cmd := launchedCommand(t, cold, config.ProviderFirecracker, 114, WithRunnerGoldens(reader)); cmd.Golden != nil {
		t.Errorf("a tier that starts cold was named %+v", cmd.Golden)
	}

	docker := forkingTier()
	docker.Provider = config.ProviderDocker

	if cmd := launchedCommand(t, docker, config.ProviderDocker, 114, WithRunnerGoldens(reader)); cmd.Golden != nil {
		t.Errorf("a Docker host was named %+v", cmd.Golden)
	}

	failed := func(context.Context, config.Tier, string, int, config.ByteSize) (*nodeapi.RunnerGolden, string, error) {
		return golden, "", errors.New("the ledger could not be read")
	}

	if cmd := launchedCommand(t, forkingTier(), config.ProviderFirecracker, 114,
		WithRunnerGoldens(failed)); cmd.Golden != nil {
		t.Errorf("a read that failed named %+v", cmd.Golden)
	}

	if cmd := launchedCommand(t, forkingTier(), config.ProviderFirecracker, 114); cmd.Golden != nil {
		t.Errorf("a plane with no reader named %+v", cmd.Golden)
	}
}

// A NODE'S REPORT THAT THE GOLDEN ITS LAUNCH NAMED WAS STALE GOES TO THE PLANE'S REPORTER (#939) as the
// golden the plane named, never one the node said; a runner restored, or cold for another reason, says
// nothing to it.
func TestAStaleReportNamesTheGoldenThePlaneNamed(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		start  *nodeapi.StartReport
		failed bool
		want   []string
	}{
		"stale": {
			start: &nodeapi.StartReport{Golden: "golden-the-node-says", Cold: nodeapi.StartColdGoldenStale},
			want:  []string{"golden-1"},
		},
		"stale, and its cold boot failed": {
			start:  &nodeapi.StartReport{Golden: "golden-1", Cold: nodeapi.StartColdGoldenStale},
			failed: true,
			want:   []string{"golden-1"},
		},
		"never released": {start: &nodeapi.StartReport{Golden: "golden-1", Cold: nodeapi.StartColdNeverReleased}},
		"restored":       {start: &nodeapi.StartReport{Golden: "golden-1", Restored: true}},
		"said nothing":   {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				mu       sync.Mutex
				reported []string
			)

			reader := func(context.Context, config.Tier, string, int, config.ByteSize) (*nodeapi.RunnerGolden, string, error) {
				return &nodeapi.RunnerGolden{ID: "golden-1", Snapshot: "snap"}, runnerStore, nil
			}

			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute,
				WithTierCatalog([]config.Tier{forkingTier()}), WithCommandTimeout(5*time.Second),
				WithRunnerGoldens(reader), WithStaleRunnerGoldens(func(golden string) {
					mu.Lock()
					defer mu.Unlock()

					reported = append(reported, golden)
				}))

			if _, err := p.Register(t.Context(), nodeapi.RegisterRequest{
				MinVersion: 114, Version: 114, Node: "n1", Provider: config.ProviderFirecracker,
				GuestOS: []config.GuestOS{config.GuestLinux}, Deployment: deployment, Incarnation: "i1", VCPU: 8,
				Memory: 32 * config.GiB, Workspaces: &nodeapi.WorkspaceCapability{Store: runnerStore},
			}); err != nil {
				t.Fatalf("register: %v", err)
			}

			lease := testLease()
			lease.Providers = []config.ProviderKind{config.ProviderFirecracker}
			lease.RequestedVCPU, lease.RequestedMemory = 2, 8*config.GiB

			launched := make(chan error, 1)

			go func() { launched <- p.NewRunner().Launch(t.Context(), lease, dispatch.Job{RequestID: 7}) }()

			cmd, took, err := p.Poll(t.Context(), "n1", "i1")
			if err != nil || !took || cmd.Golden == nil {
				t.Fatalf("the poll took %+v (took %v, err %v), want the launch naming a golden", cmd, took, err)
			}

			res := nodeapi.CommandResult{ID: cmd.ID, OK: !tc.failed, Start: tc.start}
			if tc.failed {
				res.Error = "the cold boot failed"
			}

			if err := p.Result("n1", "i1", res); err != nil {
				t.Fatalf("Result: %v", err)
			}

			select {
			case err := <-launched:
				if (err != nil) != tc.failed {
					t.Fatalf("Launch = %v, want failed %v", err, tc.failed)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the launch did not end once answered")
			}

			mu.Lock()
			defer mu.Unlock()

			if !slices.Equal(reported, tc.want) {
				t.Fatalf("reported %v stale, want %v", reported, tc.want)
			}
		})
	}
}

// A GOLDEN OF A TIER NAMING A DISK IS NAMED ONLY TO A HOST AT VersionGoldenDisk (#1895): an older node
// names the tier's disk on its fork, which its restore refuses. LITERAL VERSIONS, so moving the
// constant cannot move the boundary.
func TestARunnerGoldenOfATierNamingADiskIsNamedOnlyToAHostThatRestoresIt(t *testing.T) {
	t.Parallel()

	reader := func(context.Context, config.Tier, string, int, config.ByteSize) (*nodeapi.RunnerGolden, string, error) {
		return &nodeapi.RunnerGolden{ID: "golden-1", Snapshot: "snap"}, runnerStore, nil
	}

	sized := forkingTier()
	sized.Disk = 80 * config.GiB

	if cmd := launchedCommand(t, sized, config.ProviderFirecracker, 116, WithRunnerGoldens(reader)); cmd.Golden != nil {
		t.Errorf("a host at wire 116 was named %+v for a tier naming a disk", cmd.Golden)
	}

	if cmd := launchedCommand(t, sized, config.ProviderFirecracker, 117, WithRunnerGoldens(reader)); cmd.Golden == nil {
		t.Error("a host at wire 117 was named no golden for a tier naming a disk")
	}

	if cmd := launchedCommand(t, forkingTier(), config.ProviderFirecracker, 114,
		WithRunnerGoldens(reader)); cmd.Golden == nil {
		t.Error("a host at wire 114 was named no golden for a tier naming none")
	}
}

// A ROOT'S SIZE RIDES ONLY ON A RUNNER GOLDEN'S BUILD (#1895): the plane refuses a command of any other
// kind naming one, a golden build of an application naming one, and a negative one, before anything is
// queued.
func TestARootSizeRidesOnlyOnARunnerGoldensBuild(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))

	node := releasedNode()
	node.Provider = config.ProviderFirecracker
	node.Version, node.MinVersion = nodeapi.Version, nodeapi.MinVersion

	if _, err := p.Register(t.Context(), node); err != nil {
		t.Fatalf("register: %v", err)
	}

	for name, tc := range map[string]struct {
		kind nodeapi.CommandKind
		body nodeapi.WorkspaceCommand
	}{
		"a workspace's launch": {nodeapi.CommandWorkspaceLaunch,
			nodeapi.WorkspaceCommand{Compute: "c1", Image: "img", VCPU: 2, Memory: 4 * config.GiB, Disk: 80 * config.GiB}},
		"an application's build": {nodeapi.CommandGoldenBuild,
			nodeapi.WorkspaceCommand{Compute: "c1", Image: "img", VCPU: 2, Memory: 4 * config.GiB, Disk: 80 * config.GiB,
				Application: anApplication(t)}},
		"a negative root": {nodeapi.CommandGoldenBuild,
			nodeapi.WorkspaceCommand{Compute: "c1", Image: "img", VCPU: 2, Memory: 4 * config.GiB, Disk: -1}},
	} {
		_, _, err := p.WorkspaceCommand(t.Context(), node.Node, tc.kind, tc.body, WorkspaceDispatch{})
		if err == nil || !strings.Contains(err.Error(), "only a runner golden's build is given") {
			t.Errorf("%s naming a root: %v, want refused", name, err)
		}
	}
}

// A LAUNCH QUEUED WITH A RUNNER GOLDEN KEEPS IT ONLY FOR A PROCESS ON THE GOLDEN'S STORE (#2397): one registered
// since on another, or that names none, is given the launch without it and boots its runner cold, and a report it
// makes of a golden is of none the plane named. The golden's own store decides, not the one its host was on when it
// was chosen; a golden that names none goes to nobody; and a process below the wire that restores a golden of a tier
// naming a disk is given the launch without it, never refused a job it can run cold.
func TestARunnerGoldenIsDeliveredOnlyToAProcessOnItsStore(t *testing.T) {
	t.Parallel()

	// AND ONE THAT SAYS SINCE THAT IT STARTS EVERY RUNNER COLD (#2498).
	const replacedCold = "replaced on its store, starting runners cold"

	for name, tc := range map[string]struct {
		golden, first, replaced string
		wire                    int
		disk                    config.ByteSize
		named                   bool
	}{
		"replaced on its store":        {runnerStore, runnerStore, runnerStore, nodeapi.Version, 0, true},
		replacedCold:                   {runnerStore, runnerStore, runnerStore, nodeapi.Version, 0, false},
		"replaced on another store":    {runnerStore, runnerStore, "ceph:b/pool", nodeapi.Version, 0, false},
		"replaced naming none":         {runnerStore, runnerStore, "", nodeapi.Version, 0, false},
		"chosen of a host on another":  {runnerStore, "ceph:b/pool", "ceph:b/pool", nodeapi.Version, 0, false},
		"a golden that names no store": {"", "", "", nodeapi.Version, 0, false},
		"another store, below its disk's wire": {runnerStore, runnerStore, "ceph:b/pool", 116, 80 * config.GiB,
			false},
		"its store, below its disk's wire": {runnerStore, runnerStore, runnerStore, 116, 80 * config.GiB, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tier := forkingTier()
			tier.Disk = tc.disk

			stale := make(chan string, 1)

			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute,
				WithTierCatalog([]config.Tier{tier}), WithCommandTimeout(5*time.Second),
				WithRunnerGoldens(func(context.Context, config.Tier, string, int, config.ByteSize) (
					*nodeapi.RunnerGolden, string, error,
				) {
					return &nodeapi.RunnerGolden{ID: "golden-1", Snapshot: "snap"}, tc.golden, nil
				}), WithStaleRunnerGoldens(func(golden string) { stale <- golden }))

			register := func(incarnation, store string, wire int) {
				if _, err := p.Register(t.Context(), nodeapi.RegisterRequest{
					MinVersion: nodeapi.MinVersion, Version: wire, Node: "n1",
					Provider: config.ProviderFirecracker, GuestOS: []config.GuestOS{config.GuestLinux},
					Deployment: deployment, Incarnation: incarnation, VCPU: 8, Memory: 32 * config.GiB,
					Workspaces: &nodeapi.WorkspaceCapability{Runs: true, Store: store,
						ColdRunners: name == replacedCold && incarnation == "i2"},
				}); err != nil {
					t.Fatalf("register %s: %v", incarnation, err)
				}
			}

			register("i1", tc.first, nodeapi.Version)

			lease := testLease()
			lease.Providers = []config.ProviderKind{config.ProviderFirecracker}
			lease.RequestedVCPU, lease.RequestedMemory = 2, 8*config.GiB

			launched := make(chan error, 1)

			go func() { launched <- p.NewRunner().Launch(t.Context(), lease, dispatch.Job{RequestID: 7}) }()

			// QUEUED BEFORE THE REPLACEMENT REGISTERS, or the test stages no race.
			queuedOne(t, p, "n1")

			register("i2", tc.replaced, tc.wire)

			cmd, took, err := p.Poll(t.Context(), "n1", "i2")
			if err != nil || !took || cmd.Kind != nodeapi.CommandLaunch || (cmd.Golden != nil) != tc.named {
				t.Fatalf("the replacement took %+v (took %v, err %v), want the launch naming a golden %t", cmd, took,
					err, tc.named)
			}

			if err := p.Result("n1", "i2", nodeapi.CommandResult{ID: cmd.ID, OK: true,
				Start: &nodeapi.StartReport{Golden: "golden-1", Cold: nodeapi.StartColdGoldenStale}}); err != nil {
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

			if got := len(stale) == 1; got != tc.named {
				t.Errorf("a golden was reported stale %t, want %t", got, tc.named)
			}
		})
	}
}

// WHAT IS OF A GOLDEN GOES ONLY TO A PROCESS REGISTERED ON ITS STORE (#2397), whatever that process reads of the
// field: one that replaced it on another store, or names none, is given nothing, and the command is not attempted.
func TestACommandOfAGoldenGoesOnlyToItsStore(t *testing.T) {
	t.Parallel()

	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandBrowserLaunch, nodeapi.CommandGoldenFetch,
		nodeapi.CommandGoldenShare, nodeapi.CommandNodeFingerprint, nodeapi.CommandGoldenBuild} {
		for name, tc := range map[string]struct {
			on    string
			taken bool
		}{"its store": {runnerStore, true}, "another": {"ceph:b/pool", false}, "none": {"", false}} {
			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
				WithCommandTimeout(5*time.Second))

			node := releasedNode()
			node.Provider, node.Version, node.MinVersion = config.ProviderFirecracker, nodeapi.Version, nodeapi.MinVersion

			register := func(incarnation, store string) {
				node.Incarnation = incarnation
				node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Browsers: true, Builds: true, Store: store}

				if _, err := p.Register(t.Context(), node); err != nil {
					t.Fatalf("register: %v", err)
				}
			}

			register("i1", runnerStore)

			if target, ok := p.WorkspaceTargetOf(node.Node); !ok || target.Store != runnerStore {
				t.Errorf("the host's target names store %q, want its registration's", target.Store)
			}

			type answer struct {
				res nodeapi.CommandResult
				err error
			}

			answered := make(chan answer, 1)

			go func() {
				res, _, err := p.WorkspaceCommand(t.Context(), node.Node, kind, nodeapi.WorkspaceCommand{
					Compute: strings.Repeat("b", workspace.IDLength), Image: "img", VCPU: 2, Memory: 4 * config.GiB,
					Snapshot: "snap", Network: browserNetworkFor(kind),
					Golden: &nodeapi.SnapshotEvidence{}, Browser: browserStartFor(kind), Store: runnerStore,
				}, WorkspaceDispatch{})
				answered <- answer{res, err}
			}()

			// QUEUED ON ITS STORE, AND TAKEN BY WHATEVER REPLACED IT.
			queuedOne(t, p, node.Node)
			register("i2", tc.on)

			pollCtx, cancel := context.WithCancel(t.Context())
			polled := make(chan nodeapi.Command, 1)

			go func() {
				if cmd, took, err := p.Poll(pollCtx, node.Node, node.Incarnation); err == nil && took {
					polled <- cmd
				}
			}()

			select {
			case cmd := <-polled:
				if !tc.taken || cmd.Kind != kind || cmd.Workspace.Store != runnerStore {
					t.Errorf("%s on %s: the process was given %s naming store %q, want it given %t naming its golden's",
						kind, name, cmd.Kind, cmd.Workspace.Store, tc.taken)
				}

				if err := p.Result(node.Node, node.Incarnation, nodeapi.CommandResult{ID: cmd.ID, OK: true,
					Workspace: &nodeapi.WorkspaceResult{}}); err != nil {
					t.Errorf("%s on %s: Result: %v", kind, name, err)
				}

				<-answered
			case a := <-answered:
				if tc.taken || a.err != nil || a.res.OK || a.res.Workspace == nil || !a.res.Workspace.NotAttempted ||
					!strings.Contains(a.res.Error, "registered on store") {
					t.Errorf("%s on %s: answered %+v (%v), taken want %t", kind, name, a.res, a.err, tc.taken)
				}
			case <-time.After(10 * time.Second):
				t.Errorf("%s on %s: neither given nor refused", kind, name)
			}

			cancel()
		}
	}
}

// browserStartFor is a session's start for a browser's launch, and nothing for any other kind.
func browserStartFor(kind nodeapi.CommandKind) *nodeapi.BrowserStart {
	if kind != nodeapi.CommandBrowserLaunch {
		return nil
	}

	return &nodeapi.BrowserStart{Session: strings.Repeat("c", workspace.IDLength), Identity: "{}", Learn: true}
}

// browserNetworkFor is every public destination for a browser's launch, and none for any other kind.
func browserNetworkFor(kind nodeapi.CommandKind) *nodeapi.WorkspaceNetwork {
	if kind != nodeapi.CommandBrowserLaunch {
		return nil
	}

	return &nodeapi.WorkspaceNetwork{Public: true}
}

// queuedOne waits until node's queue holds one command.
func queuedOne(t *testing.T, p *Plane, node string) {
	t.Helper()

	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		p.mu.Lock()
		queued := len(p.nodes[node].queue)
		p.mu.Unlock()

		if queued == 1 {
			return
		}

		if time.Now().After(deadline) {
			t.Fatal("the command was never queued")
		}
	}
}
