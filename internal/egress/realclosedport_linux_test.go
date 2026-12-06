//go:build linux

package egress

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

// A CLOSED PORT IS CUT OFF AHEAD OF EVERY PEER'S VERDICT, IN THE KERNEL (#1486): a guest closed as a lost
// one is, its port's name in closed_ports, gets nothing from a peer whose own port's chain was rewritten by
// hand to accept; the cut-off an earlier release wrote, the closed port's own chain dropping behind the
// ports' output verdict, lets that peer's frames through, since the input verdict decides first; and with
// no rules at all the frame arrives, so nothing else in the sandbox stops it.
func TestRealEgressCutsAClosedPortOffAheadOfItsPeersVerdicts(t *testing.T) { //nolint:paralleltest // it owns the namespace's firewall.
	if _, ok := enterRealHost(t); !ok {
		return
	}

	dropTables(t)

	n := newRealNetwork(t, BridgePort)
	peer := n.addPeer()
	guestMAC := macIn(t, n.guestNS)
	atGuest := watchFrames(t, n.guestNS, "eth0")

	fromPeer := func(marker string) []byte {
		return ipv4Frame(guestMAC, peer.mac, netip.AddrPortFrom(peer.addr, 40000),
			netip.AddrPortFrom(n.guestAddr, 443), []byte(marker))
	}

	apply := func(script string) {
		t.Helper()

		path := filepath.Join(t.TempDir(), "rules.nft")
		if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}

		sh(t, "nft", "-f", path)
	}

	// THE CONTROL: nothing written, the peer's frame arrives.
	sendFrame(t, peer.ns, fromPeer("control-from-peer"))
	atGuest.arrives(t, "control-from-peer")

	// CLOSED AS A LOST GUEST IS, the peer's port accepting by a chain rewritten by hand.
	const key = "billet-real-closed"

	handmade := fmt.Sprintf("add chain bridge billet_egress fwd_handmade\n"+
		"add rule bridge billet_egress fwd_handmade accept\n"+
		"add element bridge billet_egress ports { %q : jump fwd_handmade }\n", peer.iface)

	apply(baseScript() + closedScript(key, n.iface, BridgePort) + handmade)

	sendFrame(t, peer.ns, fromPeer("closed-from-peer"))
	atGuest.staysAway(t, "closed-from-peer")

	// THE CUT-OFF AN EARLIER RELEASE WROTE: the closed port's own chain, behind the peer's verdict.
	apply(fmt.Sprintf("delete element bridge billet_egress closed_ports { %q }\n", n.iface) +
		fmt.Sprintf("add chain bridge billet_egress fwd_%s\nadd rule bridge billet_egress fwd_%s drop\n", key, key) +
		fmt.Sprintf("add element bridge billet_egress ports { %q : jump fwd_%s }\n", n.iface, key))

	sendFrame(t, peer.ns, fromPeer("earlier-from-peer"))
	atGuest.arrives(t, "earlier-from-peer")

	dropTables(t)
}
