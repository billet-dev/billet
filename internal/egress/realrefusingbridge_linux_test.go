//go:build linux

package egress

import (
	"net/netip"
	"slices"
	"testing"
)

// A REFUSING BRIDGE GUEST, IN THE KERNEL (#1454): an application's golden build listing a public
// host, an internal one, a neighbour on a public network its host is on, an address the operator
// denies and its node's own public address, each by its address, reaches the public host and is
// refused every other, though its list names them; a plain list on the same bridge reaches every
// one, so the refusal is the reason. Its rules are put back after a flush, and a replaced node
// process takes it back refusing, deny list and all.
func TestRealEgressRefusesARefusingBuildWhatAWorkspaceIs(t *testing.T) { //nolint:paralleltest // it owns the namespace's firewall.
	if _, ok := enterRealHost(t); !ok {
		return
	}

	dropTables(t)

	n := newRealNetwork(t, BridgePort)

	public := netip.MustParseAddr("1.1.1.1")
	denied := netip.MustParseAddr("1.0.0.1")
	own := netip.MustParseAddr("1.0.0.2")
	internal := netip.MustParseAddr("10.200.0.1")

	// A PUBLIC NETWORK THE HOST IS ON, with a neighbour on it: what a LAN on public addresses is.
	neighbour := netip.MustParseAddr("45.12.7.2")
	uplink := "eu" + n.tag

	sh(t, "ip", "addr", "add", "45.12.7.1/26", "dev", uplink)
	sh(t, "ip", "-n", n.netNS, "addr", "add", neighbour.String()+"/26", "dev", n.wan)

	for _, a := range []netip.Addr{public, denied, own, internal} {
		sh(t, "ip", "-n", n.netNS, "addr", "add", a.String()+"/32", "dev", "lo")
		takeAway("ip", "route", "del", a.String()+"/32")
		sh(t, "ip", "route", "add", a.String()+"/32", "via", "192.0.2.2")
	}

	everyone := []netip.Addr{public, denied, own, internal, neighbour}

	inNamespace(t, n.netNS, func() {
		for _, a := range everyone {
			n.listen(a, 443)
		}
	})

	listed := make([]string, 0, len(everyone))
	for _, a := range everyone {
		listed = append(listed, a.String()+"/32")
	}

	// THE CONTROLS: every one answers with no rules, and a plain list naming them reaches each.
	for _, a := range everyone {
		n.mustConnect(a, 443)
	}

	dir := t.TempDir()
	h := realHost(t, dir)
	h.own = heldOwn(t, own.String())
	a := realAttachment(n, BridgePort)

	plain, err := Compile(listed)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), a, plain); err != nil {
		t.Fatalf("Attach a plain list: %v", err)
	}

	for _, addr := range everyone {
		n.mustConnect(addr, 443)
	}

	h.Detach(t.Context(), a.Key)
	h.Take(a.Key)

	refusing, err := plain.Refusing([]netip.Prefix{netip.PrefixFrom(denied, 32)})
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), a, refusing); err != nil {
		t.Fatalf("Attach a refusing list: %v", err)
	}

	refusesWhatItMust := func() {
		t.Helper()

		n.mustConnect(public, 443)

		for _, addr := range []netip.Addr{denied, own, internal, neighbour} {
			n.mustBeRefused(addr, 443)
		}
	}

	refusesWhatItMust()

	// A FLUSH: put back at the next sweep, refusing as before.
	sh(t, "nft", "flush", "table", "bridge", "billet_egress")
	h.verify(t.Context())
	refusesWhatItMust()

	// THE NODE'S PROCESS REPLACED: the next one takes it back refusing, from its record.
	h.HandOver(t.Context())
	h.Close()

	next := realHost(t, dir)
	next.own = heldOwn(t, own.String())
	next.Reconcile(t.Context(), map[string]bool{a.Key: true})

	if g := next.live[a.Key]; g == nil || !g.policy.Refuses() ||
		!slices.Equal(g.policy.Deny(), []netip.Prefix{netip.PrefixFrom(denied, 32)}) {
		t.Fatal("the next process did not take the build back refusing, with its deny list")
	}

	refusesWhatItMust()

	next.Detach(t.Context(), a.Key)

	// AND THE RULES WERE THE REASON: gone, every one answers again.
	for _, addr := range everyone {
		n.mustConnect(addr, 443)
	}
}
