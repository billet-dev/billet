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
	h.mainRoutes = func() ([]netip.Prefix, error) { return []netip.Prefix{mainLAN}, nil }
	h.rules = rules
	h.Prepare(t.Context())

	return h
}

// provedRules are billet's two rules, nothing ahead of them.
func provedRules() (RouteRules, error) { return RouteRules{Main: true, Unreachable: true}, nil }

// A ROUTED GUEST IS REFUSED ONLY WHAT MAIN REACHES WHILE BOTH HALVES HOLD (#2088): the provider's word
// that its rules mark it, and billet's policy rules read now as billet writes them. Without either, or
// with rules that cannot be read, it is refused every table's networks, as before; and a bridge guest,
// which no rule marks, always is.
func TestARoutedGuestIsRefusedOnlyWhatMainReachesWhileBothHalvesHold(t *testing.T) {
	t.Parallel()

	refusesVPN := func(t *testing.T, h *Host, f *fakeNft, a Attachment, p *Policy) bool {
		t.Helper()

		if err := h.Attach(t.Context(), a, p); err != nil {
			t.Fatal(err)
		}

		script := scriptWith(t, f, "goto deny_"+a.Key)
		if !strings.Contains(script, mainLAN.String()) {
			t.Fatalf("the guest's rules do not refuse the host's LAN:\n%s", script)
		}

		return strings.Contains(script, vpnRouted.String())
	}

	for name, c := range map[string]struct {
		routedByMain bool
		rules        func() (RouteRules, error)
		refused      bool
	}{
		"both halves":               {routedByMain: true, rules: provedRules, refused: false},
		"the provider's word alone": {routedByMain: true, rules: func() (RouteRules, error) { return RouteRules{Main: true}, nil }, refused: true},
		"rules with another ahead":  {routedByMain: true, rules: func() (RouteRules, error) { return RouteRules{Main: true, Unreachable: true, Blocked: "x"}, nil }, refused: true},
		"rules that cannot be read": {routedByMain: true, rules: func() (RouteRules, error) { return RouteRules{}, errors.New("netlink is busy") }, refused: true},
		"the rules alone":           {routedByMain: false, rules: provedRules, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := vpnHost(t, f, c.rules)
			h.SetRoutedByMain(c.routedByMain)

			if got := refusesVPN(t, h, f, aWorkspace(), listed(t, "example.com")); got != c.refused {
				t.Errorf("a workspace's rules refuse the VPN's network: %v, want %v", got, c.refused)
			}

			onLink, err := h.OnLink()
			if err != nil {
				t.Fatal(err)
			}

			if got := slices.Contains(onLink, vpnRouted); got != c.refused {
				t.Errorf("OnLink holds the VPN's network: %v, want %v", got, c.refused)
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

	if !refusesVPN(t, h, f, aGuest(), refusing) {
		t.Error("a refusing bridge guest is not refused the VPN's network, though nothing routes it by main")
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

	h.mainRoutes = func() ([]netip.Prefix, error) { return nil, errors.New("netlink is busy") }
	if _, err := h.OnLinkByMain(); err == nil || !strings.Contains(err.Error(), "main table") {
		t.Errorf("OnLinkByMain with main's routes unread answered %v, want could-not-tell", err)
	}
}
