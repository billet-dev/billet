package app

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/deploymentid"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/firecracker"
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
// with a probe, and its stop returns only once the loop has; a node with no probe, or another backend,
// starts nothing.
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

	build := func(probeURL string) provider.Provider {
		cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker, StateDir: t.TempDir()}}
		if probeURL != "" {
			cfg.Node.Egress = &config.NodeEgress{OwnAddress: &config.NodeOwnAddress{Probe: probeURL}}
		}

		p, err := firecracker.New(deploymentid.Preflight, stagedFirecracker(t), unusedDisk{}, FirecrackerOptions(cfg)...)
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		return p
	}

	// NOTHING TO ASK: no probe, or no egress host of Firecracker's.
	for name, p := range map[string]provider.Provider{"no probe": build(""), "another backend": saysOwn{learns: true}} {
		runOwnAddressProbe(t.Context(), p)()

		if n := conns.Load(); n != 0 {
			t.Fatalf("%s: the probe was asked %d times", name, n)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stop := runOwnAddressProbe(ctx, build(probe.URL+"/"))

	deadline := time.Now().Add(10 * time.Second)
	for conns.Load() == 0 {
		if time.Now().After(deadline) {
			stop()
			t.Fatal("the node's assembly never asked its probe")
		}

		time.Sleep(10 * time.Millisecond)
	}

	stopped := make(chan struct{})

	go func() {
		defer close(stopped)

		stop()
	}()

	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the probe's loop did not return once stopped")
	}
}
