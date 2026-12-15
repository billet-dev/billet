package egress

import (
	"errors"
	"net/netip"
	"slices"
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
	refused := strings.Index(script, "goto refuse_"+guestKey)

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
	h.own = heldOwn(t, "198.51.100.9")

	h.lifecycle.Lock()
	h.routes = func() ([]netip.Prefix, error) { return nil, errors.New("netlink is busy") }
	h.lifecycle.Unlock()

	if err := h.Attach(t.Context(), aWorkspace(), Observe()); err != nil {
		t.Fatalf("an open fork whose host's networks could not be read was refused: %v", err)
	}

	first := lastScriptWith(t, f, "job_"+guestKey)
	if !strings.Contains(first, "10.0.0.0/8") || !strings.Contains(first, "198.51.100.9/32") ||
		strings.Contains(first, mainLAN.String()) {
		t.Fatalf("with its host's networks unread, the open fork is not refused the internal ranges and the "+
			"node's own address alone:\n%s", first)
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
		!strings.Contains(script, "goto refuse_"+guestKey) {
		t.Errorf("an open fork taken back is not refused %s by its own chain:\n%s", mainLAN, script)
	}
}

// AN OPEN FORK IS NEVER CLOSED FOR AN OWN ADDRESS ITS RULES DO NOT REFUSE (#2093): a listed workspace is,
// while its tables cannot be read; an open fork, open by its tier, is not, and its host's rules refuse
// it the node's addresses whatever its own chain holds.
func TestAnOpenForkIsNotClosedForAnOwnAddressLearnedWhileItsTablesCannotBeRead(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := vpnHost(t, f, provedRules)

	if err := h.Attach(t.Context(), aWorkspace(), Observe()); err != nil {
		t.Fatal(err)
	}

	h.own = heldOwn(t, "198.51.100.9")
	h.verify(t.Context())

	for _, script := range f.allScripts() {
		if strings.Contains(script, "add rule inet billet_egress_routed job_"+guestKey+" drop") {
			t.Errorf("an open fork was closed for an own address learned while its tables could not be read:\n%s",
				script)
		}
	}
}

// AN OPEN FORK'S REFUSAL GOES WITH IT (#2093): its detach deletes the chain its job chain jumps to, so
// none is left behind for every job an open tier runs.
func TestAnOpenForksRefusalIsDeletedWithIt(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := vpnHost(t, f, provedRules)

	if err := h.Attach(t.Context(), aWorkspace(), Observe()); err != nil {
		t.Fatal(err)
	}

	h.Detach(t.Context(), guestKey)

	if script := lastScriptWith(t, f, "delete chain inet billet_egress_routed job_"+guestKey); !strings.Contains(script,
		"delete chain inet billet_egress_routed refuse_"+guestKey) {
		t.Errorf("an open fork's detach left its refusal:\n%s", script)
	}
}

// AN OPEN FORK WHOSE REFUSAL ALONE WAS FLUSHED IS PUT BACK (#2093): its refusal chain is part of what
// proves its rules in force, so a flush of that chain, its job chain still jumping to it, is a rule gone.
func TestAnOpenForkWhoseRefusalAloneWasFlushedIsPutBack(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := vpnHost(t, f, provedRules)

	if err := h.Attach(t.Context(), aWorkspace(), Observe()); err != nil {
		t.Fatal(err)
	}

	h.mu.Lock()
	whole := workspaceListing(h.live[guestKey].installed)
	h.mu.Unlock()

	flushed := `{"rule":{"chain":"refuse_` + guestKey + `"}}`

	f.mu.Lock()
	f.tableListing = func(call string) string {
		listing := whole(call)
		listing = strings.ReplaceAll(listing, ","+flushed, "")

		return strings.ReplaceAll(listing, flushed+",", "")
	}
	f.mu.Unlock()

	if listing := f.tableListing("list table inet billet_egress_routed"); strings.Contains(listing, flushed) {
		t.Fatalf("the listing still holds the refusal's rules: %s", listing)
	}

	before := len(f.allScripts())
	h.verify(t.Context())

	if !slices.ContainsFunc(f.allScripts()[before:], func(s string) bool {
		return strings.Contains(s, "add rule inet billet_egress_routed refuse_"+guestKey+" drop")
	}) {
		t.Errorf("an open fork whose refusal alone was flushed was not put back:\n%s",
			strings.Join(f.allScripts()[before:], "\n"))
	}
}
