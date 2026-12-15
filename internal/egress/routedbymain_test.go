package egress

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// The networks of a host on a VPN that routes by a table of its own (#2088): its LAN, which main
// reaches, and a service address the VPN's table reaches through its tunnel.
var (
	mainLAN   = netip.MustParsePrefix("45.12.7.128/26")
	vpnRouted = netip.MustParsePrefix("172.66.3.170/32")
)

// vpnHost is a prepared host whose routes are mainLAN in main and vpnRouted in another table, and
// whose policy rules read as rules says.
func vpnHost(t *testing.T, f *fakeNft, rules func() (RouteRules, error)) *Host {
	t.Helper()

	h := aHost(t, f)
	h.routes = func() ([]netip.Prefix, error) { return []netip.Prefix{mainLAN, vpnRouted}, nil }
	h.narrowRoutes = func() ([]netip.Prefix, error) { return []netip.Prefix{mainLAN}, nil }
	h.rules = rules
	h.Prepare(t.Context())

	return h
}

// provedRules are billet's two rules, nothing ahead of them.
func provedRules() (RouteRules, error) {
	return RouteRules{Main: true, Unreachable: true, Source: netip.MustParsePrefix("127.0.0.0/8")}, nil
}

// lastScriptWith is the last script f ran holding needle.
func lastScriptWith(t *testing.T, f *fakeNft, needle string) string {
	t.Helper()

	all := f.allScripts()
	for i := len(all) - 1; i >= 0; i-- {
		if strings.Contains(all[i], needle) {
			return all[i]
		}
	}

	t.Fatalf("no script holds %q", needle)

	return ""
}

// A ROUTED GUEST IS REFUSED ONLY WHAT MAIN REACHES, AND MARKS WHAT IT ADMITS, WHILE BOTH HALVES HOLD
// (#2088): the provider's word that its rules mark it, billet's policy rules read now as billet writes
// them, and main's own routes read. Without any of them it is refused every table's networks, as
// before, and marks nothing; and a bridge guest, whose bridge the provider has not said, always is.
func TestARoutedGuestIsRefusedOnlyWhatMainReachesWhileBothHalvesHold(t *testing.T) {
	t.Parallel()

	unreadable := errors.New("netlink is busy")

	for name, c := range map[string]struct {
		routedByMain bool
		rules        func() (RouteRules, error)
		mainErr      error
		refused      bool
		// hostNarrowed says OnLink, the host's own refusal, is main's alone though this guest's is not.
		hostNarrowed bool
	}{
		"both halves": {routedByMain: true, rules: provedRules, hostNarrowed: true},
		"rules routing the host's end of the veth alone": {
			routedByMain: true, refused: true, hostNarrowed: true,
			rules: func() (RouteRules, error) {
				return RouteRules{Main: true, Unreachable: true, Source: netip.MustParsePrefix("127.0.0.1/32")}, nil
			},
		},
		"rules routing another range": {
			routedByMain: true, refused: true, hostNarrowed: true,
			rules: func() (RouteRules, error) {
				return RouteRules{Main: true, Unreachable: true, Source: netip.MustParsePrefix("10.231.0.0/18")}, nil
			},
		},
		"the provider's word alone": {routedByMain: true, rules: func() (RouteRules, error) { return RouteRules{Main: true}, nil }, refused: true},
		"rules with another ahead": {
			routedByMain: true, refused: true,
			rules: func() (RouteRules, error) { return RouteRules{Main: true, Unreachable: true, Blocked: "x"}, nil },
		},
		"rules that read as proved and failed": {
			routedByMain: true, refused: true,
			rules: func() (RouteRules, error) { return RouteRules{Main: true, Unreachable: true}, unreadable },
		},
		"main's routes unread": {routedByMain: true, rules: provedRules, mainErr: unreadable, refused: true},
		"the rules alone":      {rules: provedRules, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := vpnHost(t, f, c.rules)
			h.SetRoutedByMain(c.routedByMain)

			if c.mainErr != nil {
				h.narrowRoutes = func() ([]netip.Prefix, error) { return nil, c.mainErr }
			}

			if err := h.Attach(t.Context(), aWorkspace(), listed(t, "example.com")); err != nil {
				t.Fatal(err)
			}

			script := scriptWith(t, f, "goto deny_"+guestKey)
			if !strings.Contains(script, mainLAN.String()) {
				t.Fatalf("the guest's rules do not refuse the host's LAN:\n%s", script)
			}

			if got := strings.Contains(script, vpnRouted.String()); got != c.refused {
				t.Errorf("a workspace's rules refuse the VPN's network: %v, want %v", got, c.refused)
			}

			onLink, err := h.OnLink()
			if err != nil {
				t.Fatal(err)
			}

			if got := slices.Contains(onLink, vpnRouted); got == c.hostNarrowed {
				t.Errorf("OnLink holds the VPN's network: %v, want %v", got, !c.hostNarrowed)
			}

			if got := h.AnyRoutedByMain(); got == c.refused {
				t.Errorf("AnyRoutedByMain says %v of a guest whose rules refuse the VPN: %v", got, c.refused)
			}
		})
	}

	// A REFUSING BRIDGE GUEST IS NO ROUTED ONE: its refusal stays every table's networks.
	f := newFakeNft()
	h := vpnHost(t, f, provedRules)
	h.SetRoutedByMain(true)

	refusing, err := listed(t, "example.com").Refusing(nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), aGuest(), refusing); err != nil {
		t.Fatal(err)
	}

	if script := scriptWith(t, f, "goto deny_"+guestKey); !strings.Contains(script, vpnRouted.String()) {
		t.Errorf("a refusing bridge guest is routed by main:\n%s", script)
	}

	if h.AnyRoutedByMain() {
		t.Error("a bridge guest is said to be routed by main")
	}

	// THE PROVIDER'S OWN WRITE reads main's, whatever it last said, and only main's.
	h.SetRoutedByMain(false)

	byMain, err := h.OnLinkByMain()
	if err != nil {
		t.Fatal(err)
	}

	if slices.Contains(byMain, vpnRouted) || !slices.Contains(byMain, mainLAN) {
		t.Errorf("OnLinkByMain read %v, want %s and not %s", byMain, mainLAN, vpnRouted)
	}

	h.narrowRoutes = func() ([]netip.Prefix, error) { return nil, unreadable }
	if _, err := h.OnLinkByMain(); err == nil || !strings.Contains(err.Error(), "but by a tunnel") {
		t.Errorf("OnLinkByMain with main's routes unread answered %v, want could-not-tell", err)
	}
}

// A PUBLIC WORKSPACE ROUTED BY MAIN MAY REACH WHAT A VPN'S TABLE ROUTES (#2088): its public ranges leave
// out only what main reaches, and every table's otherwise.
func TestAPublicGuestRoutedByMainIsKeptOutOfMainsNetworksAlone(t *testing.T) {
	t.Parallel()

	for _, routed := range []bool{true, false} {
		f := newFakeNft()
		h := vpnHost(t, f, provedRules)
		h.SetRoutedByMain(routed)

		if err := h.Attach(t.Context(), aWorkspace(), Public()); err != nil {
			t.Fatal(err)
		}

		// THE VPN'S ADDRESS IS IN A PUBLIC RANGE ONLY WHEN ROUTED BY MAIN: every table's networks take it out.
		h.mu.Lock()
		installed := h.live[guestKey].installed
		h.mu.Unlock()

		inside := slices.ContainsFunc(installed.prefixes, func(p netip.Prefix) bool { return p.Contains(vpnRouted.Addr()) })
		if inside != routed || !installed.public {
			t.Errorf("routed by main %v: the VPN's address is in a public range: %v (public %v)", routed, inside,
				installed.public)
		}

		if slices.ContainsFunc(installed.prefixes, func(p netip.Prefix) bool { return p.Contains(mainLAN.Addr()) }) {
			t.Errorf("routed by main %v: the host's LAN is in a public range", routed)
		}
	}
}

// A SWEEP CARRIES A RUNNING GUEST'S RULES BOTH WAYS (#2088): narrowed and marking once its host routes it
// by main, and every table's again, marking nothing, from the sweep after that stops, and AnyRoutedByMain
// follows what is in force.
func TestASweepCarriesARunningGuestBetweenTheRoutings(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := vpnHost(t, f, provedRules)

	if err := h.Attach(t.Context(), aWorkspace(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	for i, routed := range []bool{true, false} {
		// THE RULES IN FORCE AS WRITTEN, so the sweep judges them held and rewrites them only for the change.
		local, err := h.networks()
		if err != nil {
			t.Fatal(err)
		}

		h.mu.Lock()
		listing := workspaceListing(h.live[guestKey].binding(local))
		h.mu.Unlock()

		f.mu.Lock()
		f.tableListing = listing
		f.mu.Unlock()

		h.SetRoutedByMain(routed)
		h.verify(t.Context())

		script := lastScriptWith(t, f, "goto deny_"+guestKey)
		if got := strings.Contains(script, vpnRouted.String()); got == routed {
			t.Errorf("sweep %d, routed by main %v: the guest's rules refuse the VPN: %v\n%s", i, routed, got, script)
		}

		if got := h.AnyRoutedByMain(); got != routed {
			t.Errorf("sweep %d, routed by main %v: AnyRoutedByMain says %v", i, routed, got)
		}
	}
}

// A NARROWED GUEST WHOSE ROUTING BY MAIN IS NO LONGER PROVED IS CLOSED WHILE THE TABLES CANNOT BE READ
// (#2088): another rule ahead of billet's may send it by a table whose networks its rules do not refuse,
// and its wider refusal cannot be written from what could not be read. While billet's rules still hold,
// the same unread tables leave it served, since its routing needs nothing but main's; and so does the
// provider's flag cleared by a write that ended early for another reason, which disproves nothing.
func TestANarrowedGuestWhoseRoutingIsNoLongerProvedIsClosedWhileTheTablesCannotBeRead(t *testing.T) {
	t.Parallel()

	held := RouteRules{Main: true, Unreachable: true, Source: netip.MustParsePrefix("127.0.0.0/8")}
	blocked := held
	blocked.Blocked = "a policy rule at priority 50 decides first"
	elsewhere := held
	elsewhere.Source = netip.MustParsePrefix("10.240.0.0/18")

	for name, c := range map[string]struct {
		rules    RouteRules
		rulesErr error
		flagOff  bool
		closed   bool
	}{
		"billet's rules still hold":                      {rules: held},
		"billet's rules still hold, the flag cleared":    {rules: held, flagOff: true},
		"billet's rules unread, the flag cleared":        {rulesErr: errors.New("netlink is busy"), flagOff: true},
		"a rule decides ahead of them":                   {rules: blocked, closed: true},
		"a rule decides ahead of them, the flag cleared": {rules: blocked, flagOff: true, closed: true},
		"the rules route another range":                  {rules: elsewhere, closed: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := vpnHost(t, f, provedRules)
			h.SetRoutedByMain(true)

			if err := h.Attach(t.Context(), aWorkspace(), listed(t, "example.com")); err != nil {
				t.Fatal(err)
			}

			h.mu.Lock()
			installed := h.live[guestKey].installed
			h.mu.Unlock()

			if !installed.byMain {
				t.Fatal("the guest was not narrowed to begin with")
			}

			// ITS RULES IN FORCE AS WRITTEN, so nothing but the routing decides.
			f.mu.Lock()
			f.tableListing = workspaceListing(installed)
			f.mu.Unlock()

			h.lifecycle.Lock()
			h.rules = func() (RouteRules, error) { return c.rules, c.rulesErr }
			h.routes = func() ([]netip.Prefix, error) { return nil, errors.New("a nexthop object in table 52") }
			h.lifecycle.Unlock()

			if c.flagOff {
				h.SetRoutedByMain(false)
			}

			h.verify(t.Context())

			state, ok := h.Routed()
			if !ok {
				t.Fatal("the host's state could not be read")
			}

			if closed := state.Closed[guestKey] != ""; closed != c.closed {
				t.Errorf("closed %v (%q), want %v", closed, state.Closed[guestKey], c.closed)
			}
		})
	}
}

// A LISTED GUEST ON A BRIDGE THE PROVIDER PROVED ROUTED BY MAIN IS NARROWED AS A NAMESPACED ONE IS
// (GHSA-7m25): refused every table's networks but the VPN's, once its bridge is said, and every table's
// again once it is not; a guest on another bridge, and one whose narrow view cannot be read, never.
func TestAListedBridgeGuestIsNarrowedOnlyWhileItsBridgeIsRoutedByMain(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		said       []string
		narrowErr  error
		wantNarrow bool
	}{
		"its bridge said":                  {said: []string{"billet0"}, wantNarrow: true},
		"another bridge said":              {said: []string{"billet1"}},
		"none said":                        {},
		"its bridge said, the view unread": {said: []string{"billet0"}, narrowErr: errors.New("netlink is busy")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := vpnHost(t, f, provedRules)

			if c.narrowErr != nil {
				h.lifecycle.Lock()
				h.narrowRoutes = func() ([]netip.Prefix, error) { return nil, c.narrowErr }
				h.lifecycle.Unlock()
			}

			// REFUSED WHAT A WORKSPACE IS (#1454), as a golden build's guest is.
			policy, err := listed(t, "example.com").Refusing(nil)
			if err != nil {
				t.Fatal(err)
			}

			guest := Attachment{Key: guestKey, Interface: guestTap, Network: "billet0", Kind: BridgePort, Made: true}
			if err := h.Attach(t.Context(), guest, policy); err != nil {
				t.Fatal(err)
			}

			if script := lastScriptWith(t, f, "goto deny_"+guestKey); !strings.Contains(script, vpnRouted.String()) {
				t.Fatalf("before any bridge is said, the guest is not refused the VPN's network:\n%s", script)
			}

			// ITS RULES IN FORCE AS WRITTEN, so the sweep rewrites them only for the change.
			local, err := h.networks()
			if err != nil {
				t.Fatal(err)
			}

			h.mu.Lock()
			listing := bridgeListing(h.live[guestKey].binding(local))
			h.mu.Unlock()

			f.mu.Lock()
			f.tableListing = listing
			f.mu.Unlock()

			h.SetBridgesRoutedByMain(c.said)
			h.verify(t.Context())

			script := lastScriptWith(t, f, "goto deny_"+guestKey)
			if narrowed := !strings.Contains(script, vpnRouted.String()); narrowed != c.wantNarrow {
				t.Errorf("narrowed %v, want %v:\n%s", narrowed, c.wantNarrow, script)
			}

			if !strings.Contains(script, mainLAN.String()) {
				t.Errorf("the guest is not refused main's own network:\n%s", script)
			}

			if got := h.BridgesRoutedByMain(); !slices.Equal(got, c.said) {
				t.Errorf("the bridges said read back as %q, want %q", got, c.said)
			}

			// SERVED, NEVER CLOSED, and no namespaced guest's narrowing counted for it (#2088's bookkeeping).
			if bridgeGuestClosing(h) {
				t.Error("the guest was closed")
			}

			if h.AnyRoutedByMain() {
				t.Error("a bridge guest counts as a namespaced guest whose rules may be main's")
			}

			if !c.wantNarrow {
				return
			}

			// ITS BRIDGE NO LONGER SAID: every table's networks again at the next sweep.
			h.mu.Lock()
			listing = bridgeListing(h.live[guestKey].installed)
			h.mu.Unlock()

			f.mu.Lock()
			f.tableListing = listing
			f.mu.Unlock()

			h.SetBridgesRoutedByMain(nil)
			h.verify(t.Context())

			if script := lastScriptWith(t, f, "goto deny_"+guestKey); !strings.Contains(script, vpnRouted.String()) {
				t.Errorf("once its bridge was no longer said, the guest is not refused the VPN's network:\n%s", script)
			}
		})
	}
}

// AN EVERY-TABLE READ THAT FAILS IS COULD-NOT-TELL FOR THE HOST'S RULES AROUND WORKSPACES, WHATEVER BRIDGE
// IS SAID (GHSA-7m25): a bridge said routed by main keeps that failure for the guests narrowed without it,
// and OnLink, which writes the host's rules, refuses rather than take it for a host on no network.
func TestOnLinkRefusesAnUnreadRouteDumpWithABridgeSaid(t *testing.T) {
	t.Parallel()

	h := vpnHost(t, newFakeNft(), provedRules)
	h.SetBridgesRoutedByMain([]string{"billet0"})

	h.lifecycle.Lock()
	h.routes = func() ([]netip.Prefix, error) { return nil, errors.New("netlink is busy") }
	h.lifecycle.Unlock()

	if got, err := h.OnLink(); err == nil || !strings.Contains(err.Error(), "netlink is busy") {
		t.Errorf("OnLink with the route dump unread answered %v (%v), want could-not-tell", got, err)
	}
}

// A NARROWED BRIDGE GUEST WHOSE BRIDGE IS NO LONGER SAID IS CLOSED WHILE THE TABLES CANNOT BE READ
// (GHSA-7m25): its narrowing rested on the provider's word alone, whatever #2088's rules read.
func TestANarrowedBridgeGuestNoLongerSaidIsClosedWhileTheTablesCannotBeRead(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := vpnHost(t, f, provedRules)
	h.SetBridgesRoutedByMain([]string{"billet0"})

	policy, err := listed(t, "example.com").Refusing(nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), Attachment{Key: guestKey, Interface: guestTap, Network: "billet0", Kind: BridgePort,
		Made: true}, policy); err != nil {
		t.Fatal(err)
	}

	h.mu.Lock()
	installed := h.live[guestKey].installed
	h.mu.Unlock()

	if !installed.byMain {
		t.Fatal("the guest was not narrowed to begin with")
	}

	f.mu.Lock()
	f.tableListing = bridgeListing(installed)
	f.mu.Unlock()

	h.lifecycle.Lock()
	h.routes = func() ([]netip.Prefix, error) { return nil, errors.New("netlink is busy") }
	h.lifecycle.Unlock()

	h.SetBridgesRoutedByMain(nil)
	h.verify(t.Context())

	if !bridgeGuestClosing(h) {
		t.Error("a narrowed bridge guest no longer said, its tables unread, was left open")
	}

	if script := lastScriptWith(t, f, guestTap); !strings.Contains(script, "drop") {
		t.Errorf("no drop of the guest's tap was written:\n%s", script)
	}
}

// bridgeGuestClosing says whether h closed the guest at guestKey: Routed reports namespaced guests alone.
func bridgeGuestClosing(h *Host) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	a, ok := h.live[guestKey]

	return ok && a.closing
}
