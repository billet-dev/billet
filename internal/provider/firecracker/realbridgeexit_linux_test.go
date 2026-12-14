package firecracker

import (
	"net/netip"
	"os/exec"
	"strings"
	"testing"
)

// A GUEST ON A BRIDGE NEVER LEAVES BY A VPN'S TUNNEL ONCE BILLET KEEPS ITS WAY OUT (GHSA-7m25), with real
// nftables, real policy rules and the real egress host, in a sandbox of its own: the sandbox is given what
// WARP in Include mode gives a host (`not fwmark 0x100cf lookup 65743`, its table routing an address into a
// tun nothing reads) and an Ethernet default of its own, and a bridge with a guest on it.
//
//   - Before billet keeps it, the guest's packet to that address is handed to the tun: the hole.
//   - Kept, the guest reaches the address by main, past the VPN.
//   - With billet's rules deleted by hand, the VPN's table takes the packet and the drop keeps it from the
//     tun, counted.
//   - With the drop flushed and the rules back, main routes it on its own.
//
// After the hole is shown, the tun transmits nothing more.
//
// `sudo BILLET_TEST_WORKSPACENET_NETNS=1 go test -run ^TestRealBridgeGuestsNeverLeaveByAVPNsTunnel$
// ./internal/provider/firecracker`, in the machine's own namespace.
func TestRealBridgeGuestsNeverLeaveByAVPNsTunnel(t *testing.T) { //nolint:paralleltest // it owns the namespace's firewall and rules.
	n, ok := newRealWorkspaceNet(t)
	if !ok {
		return
	}

	// EACH NAME TAKEN AWAY ONLY ONCE THIS RUN HAS MADE IT.
	made := func(gone []string, args ...string) {
		t.Helper()
		sh(t, args...)
		t.Cleanup(func() { _ = run(gone...) }) //nolint:errcheck // what this run made, if it is still there
	}

	// WARP'S SHAPE, the sandbox's alone, and main's own way out by the uplink, an Ethernet device.
	made([]string{"ip", "link", "del", "wswarp"}, "ip", "tuntap", "add", "wswarp", "mode", "tun")
	sh(t, "ip", "link", "set", "wswarp", "up")
	sh(t, "ip", "route", "add", realWorkspaceAllowed.String()+"/32", "dev", "wswarp", "table", "65743")
	made([]string{"ip", "rule", "del", "priority", "32765"},
		"ip", "rule", "add", "priority", "32765", "not", "fwmark", "0x100cf", "lookup", "65743")
	made([]string{"ip", "route", "del", "default"}, "ip", "route", "add", "default", "via", "192.0.2.2", "dev", "wsup")

	// A GUEST BRIDGE AND ITS GUEST, which reaches the outside through the host with no translation: the
	// outside routes back to it by its default.
	guestNS := "wsbg-" + n.tag

	made([]string{"ip", "link", "del", "wsbrx"}, "ip", "link", "add", "wsbrx", "type", "bridge")
	sh(t, "ip", "addr", "add", "172.31.9.1/24", "dev", "wsbrx")
	sh(t, "ip", "link", "set", "wsbrx", "up")
	made([]string{"ip", "netns", "del", guestNS}, "ip", "netns", "add", guestNS)
	made([]string{"ip", "link", "del", "wsbgx"}, "ip", "link", "add", "wsbgx", "type", "veth", "peer", "name", "eth0",
		"netns", guestNS)
	sh(t, "ip", "link", "set", "wsbgx", "master", "wsbrx")
	sh(t, "ip", "link", "set", "wsbgx", "up")
	sh(t, "ip", "-n", guestNS, "addr", "add", "172.31.9.2/24", "dev", "eth0")
	sh(t, "ip", "-n", guestNS, "link", "set", "eth0", "up")
	sh(t, "ip", "-n", guestNS, "link", "set", "lo", "up")
	sh(t, "ip", "-n", guestNS, "route", "add", "default", "via", "172.31.9.1")

	admitted := netip.AddrPortFrom(realWorkspaceAllowed, 443)

	// THE HOLE, before billet keeps anything: the VPN's rule hands the guest's packet to the tun.
	before := tunHanded(t, "wswarp")
	n.mustNotConnect(t, guestNS, admitted, "a bridge guest before billet keeps its way out")

	if got := tunHanded(t, "wswarp"); got <= before {
		t.Fatalf("control: the tun was handed %d packets, then %d: the sandbox does not route a bridge guest by "+
			"the VPN, so this proves nothing", before, got)
	}

	n.p.cfg.UntrustedBridge = "wsbrx"

	t.Cleanup(func() {
		_ = run("nft", "delete", "table", "inet", "billet_bridge_exit") //nolint:errcheck // this run's, if it is still there

		for _, bridge := range []string{"wsbr0", "wsbrx"} {
			_ = run("ip", "rule", "del", "priority", "100", "iif", bridge, "lookup", "main", "protocol", "177") //nolint:errcheck // this run's
			_ = run("ip", "rule", "del", "priority", "101", "iif", bridge, "unreachable", "protocol", "177")    //nolint:errcheck // this run's
		}
	})

	// KEPT, and read back by billet check's own read.
	if err := n.p.ensureBridgeExit(t.Context()); err != nil {
		t.Fatalf("keep the guest bridges' way out: %v", err)
	}

	report, err := n.p.CheckBridgeExit(t.Context())
	if err != nil || !report.Dropped || !report.Routed["wsbrx"].Routed || !report.Ethernet {
		t.Fatalf("billet check read the kept bridges as %+v (%v)", report, err)
	}

	sealed := tunHanded(t, "wswarp")

	n.mustConnect(t, guestNS, admitted, "a bridge guest routed by main to an address the VPN routes")

	// BILLET'S RULES DELETED BY HAND: the VPN's table takes the packet, and the drop keeps it from the tun.
	sh(t, "ip", "rule", "del", "priority", "100", "iif", "wsbrx", "lookup", "main", "protocol", "177")
	sh(t, "ip", "rule", "del", "priority", "101", "iif", "wsbrx", "unreachable", "protocol", "177")

	dropped := func() int64 {
		out, err := exec.CommandContext(t.Context(), "nft", "-j", "list", "chain", "inet", "billet_bridge_exit",
			"forward").Output()
		if err != nil {
			t.Fatalf("list the exit table: %v", err)
		}

		return counterOf(t, out, func(expr string) bool { return strings.Contains(expr, "wsbrx") })
	}

	droppedBefore := dropped()
	n.mustNotConnect(t, guestNS, admitted, "a bridge guest with billet's rules deleted by hand")

	if got := dropped(); got <= droppedBefore {
		t.Errorf("the drop counted %d, then %d: nothing kept the guest's packet from the tun", droppedBefore, got)
	}

	// THE RULES BACK AND THE DROP FLUSHED: main routes it on its own.
	if err := n.p.ensureBridgeExit(t.Context()); err != nil {
		t.Fatalf("keep the guest bridges' way out again: %v", err)
	}

	sh(t, "nft", "flush", "table", "inet", "billet_bridge_exit")
	n.mustConnect(t, guestNS, admitted, "a bridge guest routed by main with the drop flushed")

	if handed := tunHanded(t, "wswarp"); handed != sealed {
		t.Errorf("the tun was handed %d packets once billet kept the bridges' way out: a guest's packet left by the "+
			"VPN", handed-sealed)
	}
}
