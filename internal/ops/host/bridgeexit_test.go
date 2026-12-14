package host

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/provider/firecracker"
)

// BILLET CHECK SAYS HOW EACH GUEST BRIDGE LEAVES THE HOST, AND WARNS WITHOUT FAILING (GHSA-7m25): routed
// by main and kept off tunnels; by the host's own routing where the operator asks or main itself leaves by
// a tunnel; and WARNING for a bridge with no drop, one another rule decides first, one not yet routed, or
// a host that could not be read. None of it is an error, as the node refuses no launch on it.
func TestTheCheckSaysHowEachGuestBridgeLeaves(t *testing.T) {
	t.Parallel()

	routed := egress.BridgeRoute{Routed: true}
	both := []string{"billet0", "billet1"}

	for name, c := range map[string]struct {
		routing   string
		report    firecracker.BridgeExitReport
		err       error
		want      []string
		notWant   string
		noTrusted bool
	}{
		"both routed": {
			report: firecracker.BridgeExitReport{Bridges: both, Dropped: true,
				Routed: map[string]egress.BridgeRoute{"billet0": routed, "billet1": routed}},
			want:    []string{"guests on billet0 leave by the main table alone", "guests on billet1 leave by the main table alone"},
			notWant: "WARNING",
		},
		"the trusted bridge by the host": {
			routing: config.BridgeRoutingHost,
			report: firecracker.BridgeExitReport{Bridges: []string{"billet1"}, Dropped: true,
				Routed: map[string]egress.BridgeRoute{"billet1": routed}},
			want:    []string{"guests on billet0 leave by this host's own routing", "guests on billet1 leave by the main table alone"},
			notWant: "WARNING",
		},
		"no drop": {
			report: firecracker.BridgeExitReport{Bridges: both, Routed: map[string]egress.BridgeRoute{"billet0": routed,
				"billet1": routed}},
			want: []string{"WARNING: no drop keeps guests on billet0"},
		},
		"a rule ahead, said": {
			report: firecracker.BridgeExitReport{Bridges: both, Dropped: true, Routed: map[string]egress.BridgeRoute{
				"billet0": routed, "billet1": {Blocked: "a policy rule at priority 50 decides what billet1 forwards first"}}},
			want: []string{"WARNING: guests on billet1 are not routed by the main table, since a policy rule at priority 50"},
		},
		"not yet routed": {
			report: firecracker.BridgeExitReport{Bridges: both, Dropped: true,
				Routed: map[string]egress.BridgeRoute{"billet0": routed, "billet1": {}}},
			want: []string{"WARNING: guests on billet1 are not routed by the main table until the node"},
		},
		"main leaves by a tunnel": {
			report:  firecracker.BridgeExitReport{Bridges: both, Tunnel: true, Devices: []string{"wg0"}},
			want:    []string{"leave by this host's own routing, since the main table's default route leaves by wg0"},
			notWant: "WARNING",
		},
		"a tunnel route of main's beside an Ethernet default": {
			report: firecracker.BridgeExitReport{Bridges: both, Dropped: true,
				Exit:   "the main table routes a network by wg0, which is not an Ethernet device",
				Routed: map[string]egress.BridgeRoute{"billet0": routed, "billet1": routed}},
			want: []string{"WARNING: the main table routes a network by wg0", "guests on billet1 leave by the main table alone"},
		},
		"the drop unread": {
			report: firecracker.BridgeExitReport{Bridges: both, DropErr: errors.New("nft: Operation not permitted"),
				Routed: map[string]egress.BridgeRoute{"billet0": routed, "billet1": routed}},
			want:    []string{"WARNING: whether a drop keeps guests on billet0", "could not be told: nft: Operation not permitted"},
			notWant: "no drop",
		},
		"a bridge's network unread": {
			report: firecracker.BridgeExitReport{Bridges: both, Dropped: true,
				Routed: map[string]egress.BridgeRoute{"billet0": routed}},
			want: []string{"WARNING: how guests on billet1 are routed could not be told"},
		},
		"unread": {
			report: firecracker.BridgeExitReport{Bridges: both}, err: errors.New("netlink is busy"),
			want: []string{"WARNING: whether guests on the bridges", "netlink is busy"}, notWant: "no drop",
		},
		"no trusted bridge": {
			report: firecracker.BridgeExitReport{Bridges: []string{"billet1"}, Dropped: true,
				Routed: map[string]egress.BridgeRoute{"billet1": routed}},
			noTrusted: true, notWant: "own routing",
		},
	} {
		var out bytes.Buffer

		env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}
		fc := config.FirecrackerConfig{Bridge: "billet0", UntrustedBridge: "billet1", BridgeRouting: c.routing}
		if c.noTrusted {
			fc.Bridge, fc.BridgeRouting = "", config.BridgeRoutingHost
		}

		sayBridgeExit(env, fc, c.report, c.err)

		for _, want := range c.want {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: the check said %q, want %q", name, out.String(), want)
			}
		}

		if c.notWant != "" && strings.Contains(out.String(), c.notWant) {
			t.Errorf("%s: the check said %q", name, out.String())
		}
	}
}

// THE CHECK ASKS THE PROVIDER AND SAYS WHAT IT ANSWERED: checkFirecrackerHost calls CheckBridgeExit and
// hands its answer, error and all, to sayBridgeExit.
func TestTheCheckAsksForTheGuestBridgesWayOut(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("preflight.go")
	if err != nil {
		t.Fatal(err)
	}

	body := string(src)
	start := strings.Index(body, "func checkFirecrackerHost(")
	end := strings.Index(body[start:], "\n}\n")

	if start < 0 || end < 0 {
		t.Fatal("checkFirecrackerHost is not in preflight.go")
	}

	fn := body[start : start+end]
	asked, said := strings.Index(fn, "exits, exitsErr := p.CheckBridgeExit(ctx)"),
		strings.Index(fn, "sayBridgeExit(env, *cfg.Node.Firecracker, exits, exitsErr)")

	if asked < 0 || said < 0 || said < asked {
		t.Errorf("checkFirecrackerHost does not ask CheckBridgeExit and then say its answer (at %d and %d)", asked, said)
	}
}
