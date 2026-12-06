//go:build linux

package egress

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"path/filepath"
	"testing"
	"time"
)

// A WORKSPACE IS REFUSED ITS NODE'S OWN ADDRESS, IN THE KERNEL (#1437, #1509): no workspace starts
// before the node's probe has answered; one whose list names 203.0.113.0/24, started once the probe
// answers 203.0.113.7, is refused it while it still reaches .8, is refused both at once when the
// probe's loop learns .8, and goes on being refused both through a probe that fails, through the
// node's next process, which reads what was learned before it asks, and through an answer gone
// stale, when the node can no longer vouch for the address in use and still refuses every one it
// holds. The list is wider than the own address on purpose: nothing but the own address refuses it.
func TestRealEgressRefusesAWorkspaceItsNodesOwnAddress(t *testing.T) { //nolint:paralleltest // it owns the namespace's firewall.
	if _, ok := enterRealHost(t); !ok {
		return
	}

	dropTables(t)

	n := newRealNetworkWith(t, Routed, false)

	upstream := netip.MustParseAddrPort("127.0.0.1:5353")
	n.upstream.serveOn(t, upstream)

	own := netip.MustParseAddr("203.0.113.7")
	next := netip.MustParseAddr("203.0.113.8")

	// BEYOND THE HOST, routed to as the internet is.
	for _, a := range []netip.Addr{own, next} {
		sh(t, "ip", "-n", n.netNS, "addr", "add", a.String()+"/32", "dev", "lo")
		takeAway("ip", "route", "del", a.String()+"/32")
		sh(t, "ip", "route", "add", a.String()+"/32", "via", "192.0.3.2")
	}

	inNamespace(t, n.netNS, func() {
		for _, a := range []netip.Addr{own, next} {
			n.listen(a, 443)
		}
	})

	// THE CONTROLS: both answer before there are rules.
	n.mustConnect(own, 443)
	n.mustConnect(next, 443)

	p := newProbeServer(t, says("203.0.113.7\n"))

	dir := t.TempDir()
	path := filepath.Join(t.TempDir(), "own-addresses.json")

	h := realHost(t, dir)
	h.own = ownAt(t, path, p, slog.Default())

	// ONE TURN OF THE PROBE'S LOOP: its ask, and what it tells the host when what it holds changed.
	learn := func(h *Host) {
		h.own.Learn(t.Context())
		h.RefreshOwn(t.Context())
	}

	a := realAttachment(n, Routed)
	a.Upstream = upstream

	policy, err := Compile([]string{"203.0.113.0/24"})
	if err != nil {
		t.Fatal(err)
	}

	// NOTHING LEARNED YET: no workspace starts.
	if err := h.Attach(t.Context(), a, policy); !errors.Is(err, ErrOwnAddressUnlearned) {
		t.Fatalf("a workspace before the probe answered: Attach = %v, want refused", err)
	}

	running := map[string]bool{a.Key: true}

	// A RECONCILE ASKS NOTHING: still none learned.
	h.Reconcile(t.Context(), running)

	if _, refuses := h.OwnAddress(); refuses {
		t.Fatal("a reconcile learned the own address")
	}

	// THE PROBE ANSWERS: the workspace starts, refused it and nothing else.
	learn(h)

	if err := h.Attach(t.Context(), a, policy); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	n.mustBeRefused(own, 443)
	n.mustConnect(next, 443)

	// A CHANGED ADDRESS IS REFUSED AT ONCE, the old one with it.
	p.answer(says("203.0.113.8"))
	learn(h)
	n.mustBeRefused(own, 443)
	n.mustBeRefused(next, 443)

	// A PROBE THAT FAILS KEEPS THEM.
	p.answer(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		if _, err := io.WriteString(w, "203.0.113.9"); err != nil {
			panic(err)
		}
	})
	learn(h)
	h.Reconcile(t.Context(), running)
	n.mustBeRefused(own, 443)
	n.mustBeRefused(next, 443)

	// THE NODE'S PROCESS REPLACED, its probe still failing: the next one refuses what was learned.
	h.HandOver(t.Context())
	h.Close()

	successor := realHost(t, dir)
	successor.own = ownAt(t, path, p, slog.Default())
	successor.Reconcile(t.Context(), running)

	if g := successor.live[a.Key]; g == nil || !g.listed {
		t.Fatal("the next process did not take the workspace back as listed")
	}

	n.mustBeRefused(own, 443)
	n.mustBeRefused(next, 443)

	// GONE STALE (#1509): the node cannot vouch for the address in use, and the running workspace,
	// still refused every address held, runs on at the next sweep and the next turn of the loop.
	successor.own.now = func() time.Time { return time.Now().Add(2 * OwnAddressFreshFor) }

	if answer := successor.OwnAddressAnswer(); answer != OwnAddressStale {
		t.Fatalf("an answer two hours old is %v, want stale", answer)
	}

	successor.Reconcile(t.Context(), running)
	learn(successor)

	if g := successor.live[a.Key]; g == nil || g.lost {
		t.Fatal("a running workspace was stopped when its node's answer went stale")
	}

	n.mustBeRefused(own, 443)
	n.mustBeRefused(next, 443)

	successor.Detach(t.Context(), a.Key)

	// AND THE RULES WERE THE REASON: gone, both answer again.
	n.mustConnect(own, 443)
	n.mustConnect(next, 443)
}
