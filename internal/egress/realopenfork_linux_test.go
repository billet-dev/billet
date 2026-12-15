//go:build linux

package egress

import (
	"errors"
	"net/netip"
	"os/exec"
	"testing"
)

// AN OPEN GUEST IN A NAMESPACE OF ITS OWN, IN THE KERNEL (#2093): a tier's runner restored from a
// golden, with no list, reaches a public host and is refused a neighbour on a public network its host
// is on, an internal address and its node's own public address, by its own chain alone: this host
// has no table around its workspaces, so nothing else refuses them. Its rules are put back after a
// flush of its own table, still refuse it once its node's process hands it over and nothing serves
// it (#2129), and refuse it as the next process takes it back; gone, every one answers again.
func TestRealEgressRefusesAnOpenForkTheHostsNetworksOnItsOwn(t *testing.T) { //nolint:paralleltest // it owns the namespace's firewall.
	if _, ok := enterRealHost(t); !ok {
		return
	}

	dropTables(t)

	n := newRealNetwork(t, Routed)

	public := netip.MustParseAddr("1.1.1.1")
	own := netip.MustParseAddr("1.0.0.2")
	internal := netip.MustParseAddr("10.200.0.1")

	// A PUBLIC NETWORK THE HOST IS ON, with a neighbour on it: what a LAN on public addresses is.
	neighbour := netip.MustParseAddr("45.12.7.2")
	uplink := "eu" + n.tag

	sh(t, "ip", "addr", "add", "45.12.7.1/26", "dev", uplink)
	sh(t, "ip", "-n", n.netNS, "addr", "add", neighbour.String()+"/26", "dev", n.wan)

	for _, a := range []netip.Addr{public, own, internal} {
		sh(t, "ip", "-n", n.netNS, "addr", "add", a.String()+"/32", "dev", "lo")
		takeAway("ip", "route", "del", a.String()+"/32")
		sh(t, "ip", "route", "add", a.String()+"/32", "via", "192.0.3.2")
	}

	everyone := []netip.Addr{public, own, internal, neighbour}

	inNamespace(t, n.netNS, func() {
		for _, a := range everyone {
			n.listen(a, 443)
		}
	})

	// THE CONTROL: every one answers with no rules.
	for _, a := range everyone {
		n.mustConnect(a, 443)
	}

	dir := t.TempDir()
	h := realHost(t, dir)
	h.own = heldOwn(t, own.String())
	a := realAttachment(n, Routed)

	if err := h.Attach(t.Context(), a, Observe()); err != nil {
		t.Fatalf("Attach an open fork: %v", err)
	}

	refusesWhatItMust := func() {
		t.Helper()

		n.mustConnect(public, 443)

		for _, addr := range []netip.Addr{own, internal, neighbour} {
			n.mustBeRefused(addr, 443)
		}
	}

	refusesWhatItMust()

	// A FLUSH OF ITS OWN TABLE: put back at the next sweep, refusing as before.
	sh(t, "nft", "flush", "table", "inet", "billet_egress_routed")
	h.verify(t.Context())
	refusesWhatItMust()

	// HANDED OVER, NO PROCESS SERVING IT (#2129): its own chain still refuses, with no host table here.
	h.HandOver(t.Context())
	h.Close()
	refusesWhatItMust()

	// TAKEN BACK BY THE NEXT PROCESS WITH THE HOST'S ROUTES UNREAD, refusing as before: what its rules in force
	// refused is read from its chain as nft lists it, its DNS rule's protocols among it.
	h = realHost(t, dir)
	h.own = heldOwn(t, own.String())
	h.routes = func() ([]netip.Prefix, error) { return nil, errors.New("netlink is busy") }
	h.Reconcile(t.Context(), map[string]bool{a.Key: true})
	refusesWhatItMust()

	h.Detach(t.Context(), a.Key)

	// ITS REFUSAL GONE WITH IT, no chain left for the next job.
	if err := exec.CommandContext(t.Context(), "nft", "list", "chain", "inet", "billet_egress_routed", "refuse_"+a.Key).Run(); err == nil {
		t.Error("the open fork's refusal chain is still there after its detach")
	}

	// AND THE RULES WERE THE REASON: gone, every one answers again.
	for _, addr := range everyone {
		n.mustConnect(addr, 443)
	}
}
