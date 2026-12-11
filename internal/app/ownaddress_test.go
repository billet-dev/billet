package app

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deploymentid"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/firecracker"
)

// A NODE WITH node.egress.own_address BUILDS A PROVIDER THAT LEARNS ITS OWN ADDRESS (#1437),
// through FirecrackerOptions, the options its provider is built with; one without learns none.
// What it learns is kept under the node's state directory, never in its egress directory.
func TestANodeWithAProbeBuildsAProviderThatLearnsItsOwnAddress(t *testing.T) {
	t.Parallel()

	for name, probe := range map[string]string{"with a probe": "https://ipv4.example.net/", "without": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker, StateDir: t.TempDir()}}
			if probe != "" {
				cfg.Node.Egress = &config.NodeEgress{OwnAddress: &config.NodeOwnAddress{Probe: probe}}
			}

			p, err := firecracker.New(deploymentid.Preflight, stagedFirecracker(t), unusedDisk{}, FirecrackerOptions(cfg)...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			if learns, refuses := p.OwnAddress(); learns != (probe != "") || refuses {
				t.Fatalf("the provider says learns %v, refuses %v; want learns %v and nothing held", learns, refuses,
					probe != "")
			}
		})
	}

	if OwnAddresses(&config.Config{}) != nil || OwnAddresses(nil) != nil {
		t.Error("a config with no node learns an own address")
	}
}

// THE REQUIREMENT IS READ FROM server.workspaces.network.egress.require_own_address (#1437), and
// a config without the block requires nothing.
func TestTheOwnAddressRequirementIsReadFromTheWorkspacesNetwork(t *testing.T) {
	t.Parallel()

	required := &config.Config{Server: &config.ServerConfig{Workspaces: &config.WorkspacesConfig{
		Network: &config.WorkspaceNetwork{RequireOwnAddress: true}}}}

	if !ownAddressRequired(required) {
		t.Error("require_own_address: true read as not required")
	}

	for name, cfg := range map[string]*config.Config{
		"nil":           nil,
		"no server":     {},
		"no workspaces": {Server: &config.ServerConfig{}},
		"not asked": {Server: &config.ServerConfig{Workspaces: &config.WorkspacesConfig{
			Network: &config.WorkspaceNetwork{}}}},
	} {
		if ownAddressRequired(cfg) {
			t.Errorf("%s read as required", name)
		}
	}
}

// saysOwn is a provider saying what it learns and refuses of its own address, and nothing else.
type saysOwn struct {
	provider.Provider

	learns, refuses bool
}

func (s saysOwn) OwnAddress() (bool, bool) { return s.learns, s.refuses }

// WHAT A NODE REGISTERS OF ITS OWN ADDRESS IS WHAT ITS PROVIDER SAYS NOW (#1437, #1509): yes only while it
// vouches for refusing it, could-not-tell while it learns one and cannot, and nothing for a node that
// learns none or a backend that says nothing of it.
func TestWhatANodeRegistersOfItsOwnAddressIsWhatItsProviderSaysNow(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		p    provider.Provider
		want string
	}{
		{saysOwn{learns: true, refuses: true}, nodeapi.OwnAddressRefused},
		{saysOwn{learns: true}, nodeapi.OwnAddressUnlearned},
		{saysOwn{}, ""},
		{struct{ provider.Provider }{}, ""},
	} {
		if got := NodeOwnAddress(c.p); got != c.want {
			t.Errorf("NodeOwnAddress(%T %+v) = %q, want %q", c.p, c.p, got, c.want)
		}
	}
}

// THE NODE'S ASSEMBLY ASKS ITS OWN-ADDRESS PROBE ON A LOOP OF ITS OWN (#1509), from a Firecracker node
// with a probe, until it is stopped.
func TestTheNodeAsksItsProbeOnALoopOfItsOwn(t *testing.T) {
	t.Parallel()

	var conns atomic.Int32

	probe := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	probe.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	probe.StartTLS()
	t.Cleanup(probe.Close)

	cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker, StateDir: t.TempDir(),
		Egress: &config.NodeEgress{OwnAddress: &config.NodeOwnAddress{Probe: probe.URL + "/"}}}}

	p, err := firecracker.New(deploymentid.Preflight, stagedFirecracker(t), unusedDisk{}, FirecrackerOptions(cfg)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	stop := runOwnAddressProbe(t.Context(), p)
	defer stop()

	deadline := time.Now().Add(10 * time.Second)
	for conns.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the node's assembly never asked its probe")
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// THE PROBE'S STOP RETURNS ONLY ONCE ITS LOOP HAS (#1509), so the node stops it before its egress host
// closes; and a provider that is not Firecracker's runs nothing.
func TestTheProbesStopWaitsForItsLoop(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker, StateDir: t.TempDir(),
		Egress: &config.NodeEgress{OwnAddress: &config.NodeOwnAddress{Probe: "https://probe.invalid/"}}}}

	p, err := firecracker.New(deploymentid.Preflight, stagedFirecracker(t), unusedDisk{}, FirecrackerOptions(cfg)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var ran atomic.Int32

	release := make(chan struct{})
	run := func(_ *egress.Host, ctx context.Context) {
		ran.Add(1)
		<-ctx.Done()
		<-release
	}

	runOwnAddressProbeWith(t.Context(), saysOwn{learns: true}, run)()

	if ran.Load() != 0 {
		t.Fatal("a provider that is not Firecracker's ran the probe's loop")
	}

	stop := runOwnAddressProbeWith(t.Context(), p, run)
	stopped := make(chan struct{})

	go func() {
		defer close(stopped)

		stop()
	}()

	select {
	case <-stopped:
		t.Fatal("the stop returned before the loop had")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)

	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the stop did not return once the loop had")
	}

	if ran.Load() != 1 {
		t.Fatalf("the loop ran %d times, want once", ran.Load())
	}
}

// THE NODE RUNS ITS PROBE'S LOOP AND READS ITS WORD (#1509), as Node.Run is written: the loop started on a
// context the stop signal does not end, so a drain goes on learning, and stopped by a defer that runs
// before the egress host's (deferred earlier, so run later); the loop options read what the node says
// now through NodeOwnAddress.
func TestNodeRunRunsItsProbesLoopAndReadsItsWord(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("node.go")
	if err != nil {
		t.Fatal(err)
	}

	body := string(src)
	order := []string{
		"egressOpts, stopEgress := nodeEgressOptions(",
		"defer stopEgress()",
		"stopOwnAddress := runOwnAddressProbe(context.WithoutCancel(ctx), p)",
		"defer stopOwnAddress()",
	}

	at := -1
	for _, want := range order {
		i := strings.Index(body, want)
		if i < 0 || i < at {
			t.Fatalf("node.go does not say %q after what comes before it", want)
		}

		at = i
	}

	if !strings.Contains(body, "OwnAddressNow: func() string { return NodeOwnAddress(n.provider) },") {
		t.Fatal("the node's loop options do not read its own address's word through NodeOwnAddress")
	}
}
