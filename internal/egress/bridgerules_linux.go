package egress

import (
	"fmt"
	"net/netip"
	"syscall"

	"github.com/billet-dev/billet/internal/workspacenet"
)

// ReadBridgeRules reads this host's IPv4 policy rules over rtnetlink and judges what each guest bridge
// asked forwards meets in them (GHSA-7m25), by the network it carries.
func ReadBridgeRules(bridges map[string]netip.Prefix) (BridgeRules, error) {
	msgs, err := nlDump(syscall.RTM_GETRULE, syscall.AF_INET, routeRulesWhat)
	if err != nil {
		return BridgeRules{}, err
	}

	return judgeBridgeRules(msgs, bridges)
}

// judgeBridgeRules reads a rule dump's messages in the kernel's order for each bridge asked. A rule can
// match a packet the bridge forwards unless it selects another input device, or a source that holds no
// address of the bridge's network, and nothing else: anything it cannot tell apart from that is one that
// can. The first such rule after the local table's plain lookup at priority 0 must look the packet up in
// main selecting the bridge and nothing else, any more alike may follow, and the next must answer it
// unreachable the same way; whoever wrote them, since an operator's rules route as billet's do.
func judgeBridgeRules(msgs []nlMessage, bridges map[string]netip.Prefix) (BridgeRules, error) {
	rules := make([]policyRule, 0, len(msgs))

	for i := range msgs {
		if msgs[i].kind != syscall.RTM_NEWRULE {
			continue
		}

		r, err := readRule(msgs[i].data)
		if err != nil {
			return BridgeRules{}, err
		}

		rules = append(rules, r)
	}

	out := BridgeRules{Bridges: map[string]BridgeRoute{}, Owned: map[string]BridgeRoute{}}

	// BILLET'S OWN, for any bridge: an input device and nothing else, its protocol, at its priorities.
	for _, r := range rules {
		if r.iif == "" || r.others || r.src.IsValid() || r.protocol != workspacenet.RouteProtocol {
			continue
		}

		owned := out.Owned[r.iif]

		switch {
		case r.pref == workspacenet.BridgePref && r.action == frActToTbl && r.table == rtTableMain:
			owned.Lookup = true
		case r.pref == workspacenet.BridgeUnreachablePref && r.action == frActUnreachable:
			owned.Unreachable = true
		default:
			continue
		}

		out.Owned[r.iif] = owned
	}

	for bridge, network := range bridges {
		route := out.Owned[bridge]
		route.Routed, route.Blocked = bridgeRouted(rules, bridge, network)
		route.NoLocal = route.Blocked == noLocalLookup
		out.Bridges[bridge] = route
	}

	return out, nil
}

// noLocalLookup is what decides a bridge's packets first when the local table's plain lookup at priority 0
// is not seen ahead of every rule that can match them.
const noLocalLookup = "no lookup of the local table at priority 0 decides first"

// bridgeRouted judges one bridge's forwarded packets against rules, in order: routed by main or nowhere,
// or what decides them first.
func bridgeRouted(rules []policyRule, bridge string, network netip.Prefix) (bool, string) {
	const (
		wantLookup = iota
		wantUnreachable
	)

	var (
		local bool
		want  = wantLookup
	)

	// ITS OWN: the bridge as its input device, and nothing else.
	own := func(r policyRule) bool { return r.iif == bridge && !r.others && !r.src.IsValid() }

	for _, r := range rules {
		// A RULE WHOSE DEVICE IS NOT THERE matches nothing, a bridge renamed among them.
		if r.detached {
			continue
		}

		if r.pref == 0 && r.plain && !r.src.IsValid() && !r.hasMark && r.action == frActToTbl &&
			r.table == rtTableLocal {
			local = true

			continue
		}

		// ONE THAT CANNOT MATCH such a packet, said by what it selects and nothing else.
		if !r.others && ((r.iif != "" && r.iif != bridge) || (r.src.IsValid() && !r.src.Overlaps(network))) {
			continue
		}

		lookup := own(r) && r.action == frActToTbl && r.table == rtTableMain

		switch {
		case !local:
			return false, noLocalLookup
		case want == wantLookup && lookup:
			want = wantUnreachable
		case want == wantUnreachable && lookup:
		case want == wantUnreachable && own(r) && r.action == frActUnreachable:
			return true, ""
		default:
			return false, fmt.Sprintf("a policy rule at priority %d decides what %s forwards first", r.pref, bridge)
		}
	}

	if !local {
		return false, noLocalLookup
	}

	return false, ""
}
