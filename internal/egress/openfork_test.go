package egress

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
)

// AN OPEN GUEST IN A NAMESPACE OF ITS OWN IS REFUSED THE HOST'S NETWORKS BY ITS OWN CHAIN (#2093): a
// tier's runner restored from a golden, with no list, is refused the internal ranges, a network its
// host is on and the host's other addresses, after its DNS to its gateway, and is given no list.
func TestAnOpenForkIsRefusedTheHostsNetworksOnItsOwn(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := vpnHost(t, f, provedRules)

	if err := h.Attach(t.Context(), aWorkspace(), Observe()); err != nil {
		t.Fatal(err)
	}

	script := lastScriptWith(t, f, "job_"+guestKey)

	for _, want := range []string{"10.0.0.0/8", mainLAN.String(), vpnRouted.String()} {
		if !strings.Contains(script, want) {
			t.Errorf("the open fork's chain does not refuse %s:\n%s", want, script)
		}
	}

	dns := strings.Index(script, "th dport 53 meta mark set")
	refused := strings.Index(script, "goto deny_"+guestKey)

	if dns < 0 || refused < 0 || refused < dns || !strings.Contains(script[dns:refused], "accept") {
		t.Errorf("the open fork's DNS to its gateway is not accepted ahead of its refusal:\n%s", script)
	}

	if strings.Contains(script, "allow_"+guestKey) || strings.Contains(script, "denied_"+guestKey) {
		t.Errorf("the open fork was given a list:\n%s", script)
	}
}

// AN OPEN FORK WHOSE HOST'S NETWORKS CANNOT BE READ IS ATTACHED ALL THE SAME (#2093): its launch was
// never held to them, so it is refused the internal ranges alone, and the next sweep that reads them
// writes its whole refusal, a network its host is on among it.
func TestAnOpenForkWhoseHostsNetworksCannotBeReadIsRefusedThemOnceTheyCanBe(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := vpnHost(t, f, provedRules)

	h.lifecycle.Lock()
	h.routes = func() ([]netip.Prefix, error) { return nil, errors.New("netlink is busy") }
	h.lifecycle.Unlock()

	if err := h.Attach(t.Context(), aWorkspace(), Observe()); err != nil {
		t.Fatalf("an open fork whose host's networks could not be read was refused: %v", err)
	}

	first := lastScriptWith(t, f, "job_"+guestKey)
	if !strings.Contains(first, "10.0.0.0/8") || strings.Contains(first, mainLAN.String()) {
		t.Fatalf("with its host's networks unread, the open fork is not refused the internal ranges alone:\n%s", first)
	}

	// ITS RULES IN FORCE AS WRITTEN, so the sweep rewrites them only for what it reads now.
	h.mu.Lock()
	listing := workspaceListing(h.live[guestKey].installed)
	h.mu.Unlock()

	f.mu.Lock()
	f.tableListing = listing
	f.mu.Unlock()

	h.lifecycle.Lock()
	h.routes = func() ([]netip.Prefix, error) { return []netip.Prefix{mainLAN, vpnRouted}, nil }
	h.lifecycle.Unlock()

	h.verify(t.Context())

	if script := lastScriptWith(t, f, "job_"+guestKey); !strings.Contains(script, mainLAN.String()) {
		t.Errorf("once its host's networks were read, the open fork is still not refused %s:\n%s", mainLAN, script)
	}
}

// AN OPEN FORK AN EARLIER PROCESS LAUNCHED IS TAKEN BACK REFUSED THE HOST'S NETWORKS (#2093): the next
// process reads them for it as an attach does, so a network its host is on is refused by its own chain.
func TestAnOpenForkTakenBackIsRefusedTheHostsNetworksOnItsOwn(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.routedGuests = `{"nftables":[{"map":{"elem":[["bw-7",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	f.jobs = `{"nftables":[{"map":{"elem":[[` + "3001" + `,{"jump":{"target":"dns_` + guestKey + `"}}]]}}]}`

	h := aHost(t, f)
	h.routes = func() ([]netip.Prefix, error) { return []netip.Prefix{mainLAN, vpnRouted}, nil }
	h.narrowRoutes = func() ([]netip.Prefix, error) { return []netip.Prefix{mainLAN}, nil }
	h.rules = provedRules
	keepFile(t, h, aWorkspace(), Observe())
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if script := lastScriptWith(t, f, "job_"+guestKey); !strings.Contains(script, mainLAN.String()) ||
		!strings.Contains(script, "goto deny_"+guestKey) {
		t.Errorf("an open fork taken back is not refused %s by its own chain:\n%s", mainLAN, script)
	}
}
