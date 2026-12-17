package egress

import (
	"errors"
	"fmt"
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

	if strings.Contains(script, "allow_"+guestKey) || strings.Contains(script, "denied_"+guestKey) ||
		strings.Contains(script, "deny_"+guestKey) {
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

// AN OPEN FORK REMOVED AS A LIST TAKES ITS REFUSAL WITH IT (#2093): one this process lost is judged a
// list from then on (lose), whose removal names no open fork's refusal, so the chain is asked for and
// deleted where it is there.
func TestAnOpenForkRemovedAsAListTakesItsRefusalWithIt(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.refuseHeld = true
	h := vpnHost(t, f, provedRules)

	if err := h.Attach(t.Context(), aWorkspace(), Observe()); err != nil {
		t.Fatal(err)
	}

	// LOST, AS lose LEAVES IT.
	h.mu.Lock()
	h.live[guestKey].listed, h.live[guestKey].judged = true, true
	h.mu.Unlock()

	h.Detach(t.Context(), guestKey)

	if !slices.ContainsFunc(f.allScripts(), func(s string) bool {
		return strings.Contains(s, "delete chain inet billet_egress_routed refuse_"+guestKey)
	}) {
		t.Errorf("an open fork removed as a list left its refusal:\n%s", strings.Join(f.allScripts(), "\n"))
	}
}

// AN OPEN FORK WHOSE LAST WRITE FAILED IS STILL PUT BACK WHILE ITS ROUTES CANNOT BE READ (#2093): what it
// last wrote whole is what goes back, whatever a later write that failed left unrecorded.
func TestAnOpenForkWhoseLastWriteFailedIsPutBackWithoutTheHostsRoutes(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := vpnHost(t, f, provedRules)

	if err := h.Attach(t.Context(), aWorkspace(), Observe()); err != nil {
		t.Fatal(err)
	}

	// ITS RULES GONE, AND THE SWEEP'S WRITE OF THEM FAILING ONCE.
	f.mu.Lock()
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, "add chain inet billet_egress_routed job_"+guestKey) {
			return errors.New("nft was busy")
		}

		return nil
	}
	f.mu.Unlock()

	h.verify(t.Context())

	f.mu.Lock()
	f.refuse = nil
	f.mu.Unlock()

	h.lifecycle.Lock()
	h.routes = func() ([]netip.Prefix, error) { return nil, errors.New("netlink is busy") }
	h.lifecycle.Unlock()

	before := len(f.allScripts())
	h.verify(t.Context())

	if !slices.ContainsFunc(f.allScripts()[before:], func(s string) bool {
		return strings.Contains(s, "add rule ip billet_egress_nat dns_"+guestKey+" udp dport 53") &&
			strings.Contains(s, "goto refuse_"+guestKey)
	}) {
		t.Errorf("an open fork whose last write failed was not put back while its routes could not be read:\n%s",
			strings.Join(f.allScripts()[before:], "\n"))
	}
}

// AN OPEN FORK HANDED OVER KEEPS ITS REFUSAL (#2129): only its DNS goes back for the next process, its
// redirect and its connections with it, and its own chain, its refusal and the element that jumps to it
// stay, so between the two processes it is not kept off its host's networks by the host's table alone.
func TestAnOpenForkHandedOverKeepsItsRefusal(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := vpnHost(t, f, provedRules)

	if err := h.Attach(t.Context(), aWorkspace(), Observe()); err != nil {
		t.Fatal(err)
	}

	h.mu.Lock()
	mark := h.live[guestKey].mark
	h.mu.Unlock()

	// ITS NAT ELEMENTS, as its attach left them, keyed on its mark.
	f.mu.Lock()
	f.jobs = fmt.Sprintf(`{"nftables":[{"map":{"elem":[[%d,{"jump":{"target":"dns_%s"}}]]}}]}`, mark, guestKey)
	f.owners = fmt.Sprintf(`{"nftables":[{"map":{"elem":[[%d,{"jump":{"target":"own_%s"}}]]}}]}`, mark, guestKey)
	f.mu.Unlock()

	before := len(f.allScripts())
	h.HandOver(t.Context())
	after := strings.Join(f.allScripts()[before:], "\n")

	for _, gone := range []string{"delete chain inet billet_egress_routed job_" + guestKey,
		"delete chain inet billet_egress_routed refuse_" + guestKey, "delete element inet billet_egress_routed guests"} {
		if strings.Contains(after, gone) {
			t.Errorf("a handover took off an open fork's refusal (%q):\n%s", gone, after)
		}
	}

	for _, want := range []string{fmt.Sprintf("delete element ip billet_egress_nat jobs { %#x }", mark),
		fmt.Sprintf("delete element ip billet_egress_nat owners { %#x }", mark),
		"delete chain ip billet_egress_nat dns_" + guestKey, "delete chain ip billet_egress_nat own_" + guestKey} {
		if !strings.Contains(after, want) {
			t.Errorf("a handover left an open fork's DNS redirect for the next process to find (no %q):\n%s", want, after)
		}
	}

	f.mu.Lock()
	forgotten := slices.Clone(f.forgotten)
	f.mu.Unlock()

	if !slices.Contains(forgotten, mark) {
		t.Errorf("a handover left an open fork's DNS connections (mark %#x), forgot %v", mark, forgotten)
	}
}

// AN OPEN FORK TAKEN BACK WHILE ITS HOST'S NETWORKS CANNOT BE READ REFUSES WHAT ITS RULES IN FORCE DID
// (#2129): its found chain's sets, read from nft, are refused beside the internal ranges, never narrowed
// to them.
func TestAnOpenForkTakenBackOnUnreadNetworksKeepsWhatItsRulesRefused(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.routedGuests = `{"nftables":[{"map":{"elem":[["bw-7",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	f.jobs = `{"nftables":[{"map":{"elem":[[3001,{"jump":{"target":"dns_` + guestKey + `"}}]]}}]}`
	f.jobChain = foundChain(guestKey)

	h := aHost(t, f)
	h.routes = func() ([]netip.Prefix, error) { return nil, errors.New("netlink is busy") }
	h.rules = provedRules
	keepFile(t, h, aWorkspace(), Observe())
	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	script := lastScriptWith(t, f, "job_"+guestKey)

	for _, want := range []string{mainLAN.String(), "172.66.3.170/32", "198.51.100.0/25", "198.51.100.128/26"} {
		if !strings.Contains(script, want) {
			t.Errorf("an open fork taken back on unread networks is not refused %s, which its rules were:\n%s",
				want, script)
		}
	}
}

// foundChain is an open fork's job chain as nft 1.0.9 lists one (measured on billet-testenv, 2026-12-15):
// its DNS rule's protocols an anonymous set of names, a refusal's touching networks merged into a range,
// and its gateway's network a prefix outside any set.
func foundChain(key string) string {
	refuse := `{"goto": {"target": "refuse_` + key + `"}}`
	daddr := `{"match": {"op": "==", "left": {"payload": {"protocol": "ip", "field": "daddr"}}, "right": `

	return `{"nftables": [{"metainfo": {"version": "1.0.9"}}, {"chain": {"family": "inet", ` +
		`"table": "billet_egress_routed", "name": "job_` + key + `"}}, ` +
		`{"rule": {"chain": "job_` + key + `", "expr": [` + daddr + `"127.0.0.1"}}, {"match": {"op": "==", ` +
		`"left": {"meta": {"key": "l4proto"}}, "right": {"set": ["tcp", "udp"]}}}, {"match": {"op": "==", ` +
		`"left": {"payload": {"protocol": "th", "field": "dport"}}, "right": 53}}, {"mangle": {"key": ` +
		`{"meta": {"key": "mark"}}, "value": 1}}, {"accept": null}]}}, ` +
		`{"rule": {"chain": "job_` + key + `", "expr": [` + daddr + `{"set": ["172.66.3.170", ` +
		`{"range": ["198.51.100.0", "198.51.100.191"]}]}}}, ` + refuse + `]}}, ` +
		`{"rule": {"chain": "job_` + key + `", "expr": [` + daddr + `{"prefix": {"addr": "127.0.0.0", "len": 30}}}}, ` +
		refuse + `]}}, ` +
		`{"rule": {"chain": "job_` + key + `", "expr": [` + daddr + `{"set": [{"prefix": {"addr": "10.0.0.0", ` +
		`"len": 8}}, {"prefix": {"addr": "45.12.7.128", "len": 26}}]}}}, ` + refuse + `]}}]}`
}

// WHAT AN OPEN FORK'S RULES REFUSE IS READ FROM ITS REFUSAL'S RULES ALONE (#2129): never its DNS rule's
// protocols, which nft lists as a set too; a merged range as the prefixes that cover exactly it.
func TestWhatAFoundChainRefusesIsReadFromItsRefusalAlone(t *testing.T) {
	t.Parallel()

	got, err := refusedBy([]byte(foundChain(guestKey)), "refuse_"+guestKey)
	if err != nil {
		t.Fatal(err)
	}

	want := []netip.Prefix{netip.MustParsePrefix("172.66.3.170/32"), netip.MustParsePrefix("198.51.100.0/25"),
		netip.MustParsePrefix("198.51.100.128/26"), netip.MustParsePrefix("127.0.0.0/30"),
		netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("45.12.7.128/26")}
	if !slices.Equal(got, want) {
		t.Errorf("a found chain refuses %v, want %v", got, want)
	}

	if none, err := refusedBy([]byte(foundChain(guestKey)), "refuse_another"); err != nil || len(none) != 0 {
		t.Errorf("rules going elsewhere were read as a refusal: %v (%v)", none, err)
	}
}

// AN OPEN FORK WHOSE FOUND CHAIN DROPS EVERYTHING, OR CANNOT BE READ, IS NOT TAKEN BACK ON UNREAD NETWORKS
// (#2129): a close of this node's refuses everything, which no list of networks says, so writing its rules
// from what can be read would refuse it less; it stays as its rules left it until a sweep reads them.
func TestAnOpenForkWhoseFoundChainIsClosedOrUnreadIsNotTakenBackOnUnreadNetworks(t *testing.T) {
	t.Parallel()

	for name, chain := range map[string]string{
		"closed": `{"nftables": [{"rule": {"chain": "job_` + guestKey + `", "expr": [{"drop": null}]}}]}`,
		"unread": "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			f.routedGuests = `{"nftables":[{"map":{"elem":[["bw-7",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
			f.jobs = `{"nftables":[{"map":{"elem":[[3001,{"jump":{"target":"dns_` + guestKey + `"}}]]}}]}`
			f.jobChain = chain

			h := aHost(t, f)
			h.routes = func() ([]netip.Prefix, error) { return nil, errors.New("netlink is busy") }
			h.rules = provedRules
			keepFile(t, h, aWorkspace(), Observe())
			h.Prepare(t.Context())
			h.Reconcile(t.Context(), map[string]bool{guestKey: true})

			for _, script := range f.allScripts() {
				if strings.Contains(script, "add chain inet billet_egress_routed refuse_"+guestKey) {
					t.Errorf("an open fork whose found chain is %s was written refusing what could be read:\n%s",
						name, script)
				}
			}
		})
	}
}
