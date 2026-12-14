package host

import (
	"bytes"
	"errors"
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
		routing string
		report  firecracker.BridgeExitReport
		err     error
		want    []string
		notWant string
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
		"a rule ahead": {
			report: firecracker.BridgeExitReport{Bridges: both, Dropped: true, Routed: map[string]egress.BridgeRoute{
				"billet0": routed, "billet1": {Blocked: "a policy rule at priority 50 decides what billet1 forwards first"}}},
			want: []string{"WARNING: guests on billet1 are not routed by the main table, since a policy rule at priority 50"},
		},
		"not yet routed": {
			report: firecracker.BridgeExitReport{Bridges: both, Dropped: true,
				Routed: map[string]egress.BridgeRoute{"billet0": routed}},
			want: []string{"WARNING: guests on billet1 are not routed by the main table until the node"},
		},
		"main leaves by a tunnel": {
			report:  firecracker.BridgeExitReport{Bridges: both, NotFit: "the main table's default route leaves by wg0"},
			want:    []string{"leave by this host's own routing, since the main table's default route leaves by wg0"},
			notWant: "WARNING",
		},
		"unread": {err: errors.New("netlink is busy"), want: []string{"WARNING: whether guests on the bridges", "netlink is busy"}},
	} {
		var out bytes.Buffer

		env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}
		sayBridgeExit(env, config.FirecrackerConfig{Bridge: "billet0", UntrustedBridge: "billet1",
			BridgeRouting: c.routing}, c.report, c.err)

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
