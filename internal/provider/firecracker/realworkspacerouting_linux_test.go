package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// A WORKSPACE ROUTED BY MAIN REACHES WHAT ITS LIST ADMITS PAST A VPN THAT ROUTES BY A TABLE OF ITS OWN,
// AND NEVER THROUGH IT (#2088), with real nftables, real policy rules and the real egress host, in a
// sandbox of its own as TestRealWorkspaceNetworks is: the sandbox is given what WARP in Include mode
// gives a host (`not fwmark 0x100cf lookup 65743`, measured on the reference deployment's ubuntu-01,
// 2026-12-14), whose table routes the address the guest's list admits into a tun nothing reads.
//
//   - Routed by the host, the guest is refused that address by its own chain (a reset, counted), which
//     the host's networks hold.
//   - Routed by main, it reaches it by the main table's route, past the VPN.
//   - With billet's policy rules taken away by hand, its packet would be handed to the VPN's table, and
//     the host's rules drop it at the tunnel rather than let it out there.
//   - Routed by the host once more, billet's rules are gone and the guest's own chain refuses it again.
//
// Throughout, the tun transmits nothing: no packet of the guest's ever left by the VPN.
//
// `sudo BILLET_TEST_WORKSPACENET_NETNS=1 go test -run ^TestRealWorkspaceNetworksRoutedByMain$
// ./internal/provider/firecracker`, in the machine's own namespace.
func TestRealWorkspaceNetworksRoutedByMain(t *testing.T) { //nolint:paralleltest // it owns the namespace's firewall.
	n, ok := newRealWorkspaceNet(t)
	if !ok {
		return
	}

	// WARP'S SHAPE, the sandbox's alone: a tun nothing reads, its table routing the admitted address
	// into it, and its rule ahead of main for every packet without its own mark.
	sh(t, "ip", "tuntap", "add", "wswarp", "mode", "tun")
	t.Cleanup(func() { _ = run("ip", "link", "del", "wswarp") }) //nolint:errcheck // this run's, if it is still there
	sh(t, "ip", "link", "set", "wswarp", "up")
	sh(t, "ip", "route", "add", realWorkspaceAllowed.String()+"/32", "dev", "wswarp", "table", "65743")
	sh(t, "ip", "rule", "add", "priority", "32765", "not", "fwmark", "0x100cf", "lookup", "65743")
	t.Cleanup(func() { _ = run("ip", "rule", "del", "priority", "32765") }) //nolint:errcheck // this run's

	a := n.workspace(t, "a", provider.InstanceName("a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5"))
	admitted := netip.AddrPortFrom(realWorkspaceAllowed, 443)
	running := map[string]bool{a.name: true}
	key := strings.TrimPrefix(egressVerdict(t, a.link.Host), "jump job_")

	resolve := func() {
		t.Helper()

		if addr, err := n.resolve(t, a.guestNS); err != nil || addr != realWorkspaceAllowed {
			t.Fatalf("the guest resolved allowed.test to %s (%v), want %s", addr, err, realWorkspaceAllowed)
		}
	}

	// refusedByItsChain asserts the guest's own chain refused the admitted address: a reset, counted.
	refusedByItsChain := func(what string) {
		t.Helper()

		denied := egressDenied(t, key)

		if err := dialIn(t, a.guestNS, admitted); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Errorf("%s: %v, want it reset by its own chain", what, err)
		}

		if got := egressDenied(t, key); got <= denied {
			t.Errorf("%s: the guest's refusal counted %d, then %d", what, denied, got)
		}
	}

	resolve()
	refusedByItsChain("the guest routed by the host, to what the VPN's table routes")

	lasting := context.WithoutCancel(t.Context())

	t.Cleanup(func() {
		n.p.cfg.WorkspaceRouting = config.WorkspaceRoutingHost
		if err := n.p.ensureHostRules(lasting); err != nil {
			t.Errorf("route guests by the host again: %v", err)
		}
	})

	// ROUTED BY MAIN: billet's rules for the workspace range proved, and the guest's own rules narrowed at
	// the sweep that follows.
	n.p.cfg.WorkspaceRouting = config.WorkspaceRoutingMain
	if err := n.p.ensureHostRules(t.Context()); err != nil {
		t.Fatalf("route guests by main: %v", err)
	}

	rules, err := egress.ReadRouteRules()
	if err != nil || !rules.Proved() {
		t.Fatalf("billet's rules read back as %+v (%v), want proved", rules, err)
	}

	n.p.egress.Reconcile(t.Context(), running)

	if !n.p.egress.AnyRoutedByMain() {
		t.Fatal("the guest's own rules are not routed by main after the sweep")
	}

	resolve()
	n.mustConnect(t, a.guestNS, admitted, "the guest routed by main to an address its list admits")

	// A PACKET CONNTRACK DOES NOT TRACK, ITS SOURCE THE GUEST'S OWN, the host's workspace table flushed so
	// nothing of the host's would stop it: dropped in the namespace's own table, which no flush on the host
	// reaches, before the masquerade it would have escaped; and never handed to the VPN's tun (checked at the
	// end with everything else the guest sent).
	sh(t, "nft", "flush", "table", "inet", "billet_workspace")

	invalid := func() int64 {
		out, err := exec.CommandContext(t.Context(), "nsenter", "--net="+a.net.ns.Path(), "--", "nft", "-j", "list",
			"chain", "inet", "billet_ws", "forward").Output()
		if err != nil {
			t.Fatalf("list the namespace's forward chain: %v", err)
		}

		return counterOf(t, out, func(expr string) bool {
			return strings.Contains(expr, "invalid") && strings.Contains(expr, "drop")
		})
	}

	invalidBefore := invalid()
	sendSpoofed(t, a.guestNS, netip.MustParseAddr("198.51.100.77"), admitted)

	deadline := time.Now().Add(2 * time.Second)
	for invalid() <= invalidBefore && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}

	if got := invalid(); got <= invalidBefore {
		t.Errorf("the namespace's drop of what conntrack cannot track counted %d, then %d: a spoofed packet passed",
			invalidBefore, got)
	}

	if err := n.p.ensureHostRules(t.Context()); err != nil {
		t.Fatalf("put the host's workspace table back: %v", err)
	}

	// THE KERNEL'S RULES ROUTE IT BY ITS SOURCE, the host's workspace table flushed: its way by main needs
	// nothing of nftables.
	sh(t, "nft", "flush", "table", "inet", "billet_workspace")
	n.mustConnect(t, a.guestNS, admitted, "the guest routed by main with the host's workspace table flushed")

	if err := n.p.ensureHostRules(t.Context()); err != nil {
		t.Fatalf("put the host's workspace table back: %v", err)
	}

	// BILLET'S RULES TAKEN AWAY BY HAND: the guest's own chain still narrowed, so the VPN's rule would take
	// its packet, and the host's rules drop it at the tunnel.
	tunnel := func() int64 {
		return hostCounterOf(t, "forward", func(expr string) bool { return strings.Contains(expr, "oiftype") })
	}

	before := tunnel()
	lookup, unreachable := workspacenet.RouteLookupArgs(n.p.pool), workspacenet.RouteUnreachableArgs(n.p.pool)

	for _, args := range [][]string{lookup, unreachable} {
		sh(t, append([]string{"ip", "rule", "del"}, args...)...)
	}

	n.mustNotConnect(t, a.guestNS, admitted, "the guest routed by main with billet's rules gone, into the VPN")

	if after := tunnel(); after <= before {
		t.Errorf("the host's refusal of a tunnel counted %d, then %d: it did not drop the guest's packet", before, after)
	}

	// PUT BACK, as the next write does.
	if err := n.p.ensureHostRules(t.Context()); err != nil {
		t.Fatalf("route guests by main again: %v", err)
	}

	n.mustConnect(t, a.guestNS, admitted, "the guest routed by main once its rules are back")

	// ROUTED BY THE HOST ONCE MORE: the guest's own chain every table's again at the sweep, then billet's
	// rules gone at the write after it, and the VPN's network refused by the guest's own chain.
	n.p.cfg.WorkspaceRouting = config.WorkspaceRoutingHost
	if err := n.p.ensureHostRules(t.Context()); err != nil {
		t.Fatalf("route guests by the host again: %v", err)
	}

	n.p.egress.Reconcile(t.Context(), running)

	if n.p.egress.AnyRoutedByMain() {
		t.Fatal("the guest's own rules are still routed by main after the sweep")
	}

	if err := n.p.ensureHostRules(t.Context()); err != nil {
		t.Fatalf("route guests by the host, the sweep done: %v", err)
	}

	if rules, err := egress.ReadRouteRules(); err != nil || rules.Main || rules.Unreachable {
		t.Errorf("billet's rules read as %+v (%v) once guests are routed by the host, want none", rules, err)
	}

	refusedByItsChain("the guest routed by the host once more, to what the VPN's table routes")

	// NOTHING OF THE GUEST'S EVER LEFT BY THE VPN: a tun nothing reads counts what it is handed as
	// dropped, so both count.
	if handed := tunHanded(t, "wswarp"); handed != 0 {
		t.Errorf("the VPN's tun was handed %d packets of the guest's", handed)
	}

	// AND THE COUNT SEES WHAT IT IS HANDED: the sandbox's own packet to the same address, by the VPN's rule.
	_ = exec.CommandContext(t.Context(), "ping", "-c", "1", "-W", "1", realWorkspaceAllowed.String()).Run() //nolint:errcheck // into a tun nothing reads, which answers nothing

	if handed := tunHanded(t, "wswarp"); handed == 0 {
		t.Error("control: the VPN's tun counted nothing of a packet the host sent by its rule")
	}
}

// tunHanded is how many packets a device of this namespace has been handed to send, sent or dropped, as
// the kernel counts them; a listing without the counters fails the test, never reads as none.
func tunHanded(t *testing.T, dev string) int64 {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "ip", "-s", "-j", "link", "show", "dev", dev).Output()
	if err != nil {
		t.Fatalf("read %s's counters: %v", dev, err)
	}

	var links []struct {
		Stats *struct {
			TX *struct {
				Packets *int64 `json:"packets"`
				Dropped *int64 `json:"dropped"`
			} `json:"tx"`
		} `json:"stats64"`
	}

	if err := json.Unmarshal(out, &links); err != nil || len(links) != 1 || links[0].Stats == nil ||
		links[0].Stats.TX == nil || links[0].Stats.TX.Packets == nil || links[0].Stats.TX.Dropped == nil {
		t.Fatalf("read %s's counters: %v: %s", dev, err, out)
	}

	return *links[0].Stats.TX.Packets + *links[0].Stats.TX.Dropped
}
