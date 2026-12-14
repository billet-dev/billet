package egress

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/workspacenet"
)

// A GUEST BRIDGE IS ROUTED BY MAIN OR NOWHERE ONLY AS ITS RULES DECIDE IT, WHOEVER WROTE THEM (GHSA-7m25):
// the first rule after the local table's lookup that can match what the bridge forwards looks it up in
// main selecting the bridge and nothing else, any more alike may follow, and the next answers it
// unreachable the same way. A rule for another bridge, or one selecting a source outside the bridge's
// network, cannot match and is passed over; a VPN's rule ahead, one selecting the bridge and more, an
// inversion, or a missing local lookup decides first. Billet's own are told by protocol and priority.
func TestAGuestBridgeIsRoutedByMainOnlyAsItsRulesDecide(t *testing.T) {
	t.Parallel()

	const bridge = "billet1"

	network := netip.MustParsePrefix("172.31.1.0/24")

	iif := func(name string) ruleAttr { return ruleAttr{fraIifname, []byte(name + "\x00")} }
	lookupOn := func(name string, pref uint32, extra ...ruleAttr) nlMessage {
		return ruleMsg(rtTableMain, frActToTbl, 0, append([]ruleAttr{u32(fraTable, rtTableMain),
			u32(fraSuppressPrefixlen, noSuppress), u32(fraPriority, pref), iif(name)}, extra...)...)
	}
	unreachableOn := func(name string, pref uint32, extra ...ruleAttr) nlMessage {
		return ruleMsg(0, frActUnreachable, 0, append([]ruleAttr{u32(fraTable, 0),
			u32(fraSuppressPrefixlen, noSuppress), u32(fraPriority, pref), iif(name)}, extra...)...)
	}

	billets := []nlMessage{
		unreachableOn(bridge, workspacenet.BridgeUnreachablePref, billetProt),
		lookupOn(bridge, workspacenet.BridgePref, billetProt),
	}
	// The kernel lists rules by priority, so billet's lookup at 100 comes before its unreachable at 101.
	billetsListed := []nlMessage{billets[1], billets[0]}
	operators := []nlMessage{lookupOn(bridge, workspacenet.BridgePref, proto(3)),
		unreachableOn(bridge, workspacenet.BridgeUnreachablePref, proto(3))}

	for name, c := range map[string]struct {
		msgs                []nlMessage
		routed              bool
		blocked             string
		lookup, unreachable bool
	}{
		"billet's, a VPN's after": {
			msgs: append(append([]nlMessage{localRule}, billetsListed...), vpnRule), routed: true, lookup: true,
			unreachable: true,
		},
		"an operator's alike, beside billet's": {
			msgs:   []nlMessage{localRule, operators[0], billetsListed[0], operators[1], billetsListed[1], vpnRule},
			routed: true, lookup: true, unreachable: true,
		},
		"an operator's alone": {msgs: []nlMessage{localRule, operators[0], operators[1], vpnRule}, routed: true},
		"billet's for #2088's range and another bridge's, passed over": {
			msgs: []nlMessage{localRule, billetMain, billetUnreachable, lookupOn("billet0", 100),
				unreachableOn("billet0", 101), billetsListed[0], billetsListed[1], vpnRule},
			routed: true, lookup: true, unreachable: true,
		},
		"none, the VPN's first":      {msgs: []nlMessage{localRule, vpnRule}, blocked: "priority 32765"},
		"the lookup alone":           {msgs: []nlMessage{localRule, billetsListed[0], vpnRule}, blocked: "priority 32765", lookup: true},
		"the unreachable rule alone": {msgs: []nlMessage{localRule, billetsListed[1]}, blocked: "priority 101", unreachable: true},
		"a VPN's rule ahead": {
			msgs: append([]nlMessage{localRule, ruleMsg(0, frActToTbl, 0x2, u32(fraTable, 65743), u32(fraPriority, 50),
				u32(fraFwmark, 0x100cf), u32(fraFwmask, 0xffffffff))}, billetsListed...),
			blocked: "priority 50", lookup: true, unreachable: true,
		},
		"a rule ahead from a source in the bridge's network": {
			msgs: append([]nlMessage{localRule, fromRange(ruleMsg(0, frActToTbl, 0, u32(fraTable, 100),
				u32(fraPriority, 60)), netip.MustParsePrefix("172.31.1.0/25"))}, billetsListed...),
			blocked: "priority 60", lookup: true, unreachable: true,
		},
		"a lookup selecting the bridge and a mark": {
			msgs:    []nlMessage{localRule, lookupOn(bridge, 100, u32(fraFwmark, 1), u32(fraFwmask, 1)), billetsListed[1]},
			blocked: "priority 100", unreachable: true,
		},
		"an inverted lookup on the bridge": {
			msgs: []nlMessage{localRule, ruleMsg(rtTableMain, frActToTbl, 0x2, u32(fraTable, rtTableMain),
				u32(fraPriority, 100), iif(bridge)), billetsListed[1]},
			blocked: "priority 100", unreachable: true,
		},
		"no local lookup": {msgs: billetsListed, blocked: "local table", lookup: true, unreachable: true},
		"the bridge looked up in the VPN's table first": {
			msgs: []nlMessage{localRule, ruleMsg(0, frActToTbl, 0, u32(fraTable, 65743), u32(fraPriority, 100),
				iif(bridge)), billetsListed[1]},
			blocked: "priority 100", unreachable: true,
		},
		"billet's lookup, then the bridge looked up in the VPN's table": {
			msgs: []nlMessage{localRule, billetsListed[0], ruleMsg(0, frActToTbl, 0, u32(fraTable, 65743),
				u32(fraPriority, 101), iif(bridge))},
			blocked: "priority 101", lookup: true,
		},
		"another bridge's rule, inverted, ahead": {
			msgs: append([]nlMessage{localRule, ruleMsg(0, frActToTbl, 0x2, u32(fraTable, 65743), u32(fraPriority, 50),
				iif("billet0"))}, billetsListed...),
			blocked: "priority 50", lookup: true, unreachable: true,
		},
		"a rule from outside the bridge's network, inverted, ahead": {
			msgs: append([]nlMessage{localRule, fromRange(ruleMsg(0, frActToTbl, 0x2, u32(fraTable, 65743),
				u32(fraPriority, 50)), netip.MustParsePrefix("10.9.0.0/16"))}, billetsListed...),
			blocked: "priority 50", lookup: true, unreachable: true,
		},
		"an unreachable rule on the bridge for half its network": {
			msgs: []nlMessage{localRule, billetsListed[0], fromRange(unreachableOn(bridge, 101),
				netip.MustParsePrefix("172.31.1.0/25"))},
			blocked: "priority 101", lookup: true,
		},
		"a lookup on the bridge that suppresses": {
			msgs: []nlMessage{localRule, ruleMsg(rtTableMain, frActToTbl, 0, u32(fraTable, rtTableMain),
				u32(fraSuppressPrefixlen, 0), u32(fraPriority, 100), iif(bridge)), billetsListed[1]},
			blocked: "priority 100", unreachable: true,
		},
		"the lookup and nothing after it": {msgs: []nlMessage{localRule, billetsListed[0]}, lookup: true},
		"a rule for a bridge renamed away, its device gone, ahead": {
			msgs: append([]nlMessage{localRule, ruleMsg(0, frActToTbl, fibRuleIifDetached, u32(fraTable, 65743),
				u32(fraPriority, 50), iif("billet9"))}, billetsListed...),
			routed: true, lookup: true, unreachable: true,
		},
		"a rule out of a device that is gone, ahead": {
			msgs: append([]nlMessage{localRule, ruleMsg(0, frActToTbl, fibRuleOifDetached, u32(fraTable, 65743),
				u32(fraPriority, 50), ruleAttr{17, []byte("gone0\x00")})}, billetsListed...),
			routed: true, lookup: true, unreachable: true,
		},
		"no local lookup, nothing for the bridge": {msgs: []nlMessage{lookupOn("billet0", 100)}, blocked: "local table"},
		"nothing at all": {msgs: nil, blocked: "local table"},
		"a lookup of local at priority 0 from one source": {
			msgs: append([]nlMessage{fromRange(ruleMsg(rtTableLocal, frActToTbl, 0, u32(fraTable, rtTableLocal)),
				netip.MustParsePrefix("10.0.0.0/8"))}, billetsListed...),
			blocked: "local table", lookup: true, unreachable: true,
		},
		"the local table answered unreachable at priority 0": {
			msgs: append([]nlMessage{ruleMsg(rtTableLocal, frActUnreachable, 0, u32(fraTable, rtTableLocal))},
				billetsListed...),
			blocked: "local table", lookup: true, unreachable: true,
		},
		"a plain lookup of the VPN's table ahead": {
			msgs: append([]nlMessage{localRule, ruleMsg(0, frActToTbl, 0, u32(fraTable, 65743), u32(fraPriority, 50))},
				billetsListed...),
			blocked: "priority 50", lookup: true, unreachable: true,
		},
		"the VPN's table looked up at priority 0, no local lookup": {
			msgs:    append([]nlMessage{ruleMsg(0, frActToTbl, 0, u32(fraTable, 65743))}, billetsListed...),
			blocked: "local table", lookup: true, unreachable: true,
		},
		"a lookup of local at priority 0 on an input device": {
			msgs: append([]nlMessage{ruleMsg(rtTableLocal, frActToTbl, 0, u32(fraTable, rtTableLocal), iif("eno2np1"))},
				billetsListed...),
			blocked: "local table", lookup: true, unreachable: true,
		},
		"a lookup of local at priority 5": {
			msgs: append([]nlMessage{ruleMsg(rtTableLocal, frActToTbl, 0, u32(fraTable, rtTableLocal), u32(fraPriority, 5))},
				billetsListed...),
			blocked: "local table", lookup: true, unreachable: true,
		},
		"a lookup on the bridge to one destination": {
			msgs:    []nlMessage{localRule, withDst(lookupOn(bridge, 100, billetProt), "203.0.113.0", 24), billetsListed[1]},
			blocked: "priority 100", unreachable: true,
		},
		"a lookup on the bridge out of one device": {
			msgs:    []nlMessage{localRule, lookupOn(bridge, 100, billetProt, ruleAttr{17, []byte("wg0\x00")}), billetsListed[1]},
			blocked: "priority 100", unreachable: true,
		},
		"a lookup of local at priority 0 with a mark": {
			msgs: append([]nlMessage{ruleMsg(rtTableLocal, frActToTbl, 0, u32(fraTable, rtTableLocal),
				u32(fraFwmark, 1), u32(fraFwmask, 1))}, billetsListed...),
			blocked: "local table", lookup: true, unreachable: true,
		},
	} {
		got, err := judgeBridgeRules(c.msgs, map[string]netip.Prefix{bridge: network})
		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		r := got.Bridges[bridge]

		// NO LOCAL LOOKUP SAID AS ITS OWN, so billet adds no rule ahead of the host's own addresses.
		if r.NoLocal != strings.Contains(c.blocked, "local table") {
			t.Errorf("%s: no local lookup read as %v", name, r.NoLocal)
		}

		if r.Routed != c.routed || (c.blocked == "") != (r.Blocked == "") || !strings.Contains(r.Blocked, c.blocked) ||
			r.Lookup != c.lookup || r.Unreachable != c.unreachable {
			t.Errorf("%s: read as %+v, want routed %v, blocked %q, billet's lookup %v and unreachable %v", name, r,
				c.routed, c.blocked, c.lookup, c.unreachable)
		}
	}

	// BILLET'S OWN FOR A BRIDGE NO LONGER ASKED are named, so they come off; one of its protocol that
	// differs in anything else is not billet's.
	got, err := judgeBridgeRules([]nlMessage{localRule, lookupOn("billet0", 100, billetProt),
		unreachableOn("billet0", 101, billetProt), lookupOn("billet9", 100, proto(3)),
		lookupOn("billet7", 100, billetProt, u32(fraFwmark, 1)), lookupOn("billet6", 102, billetProt),
		ruleMsg(0, frActToTbl, 0, u32(fraTable, 65743), u32(fraPriority, 100), iif("billet4"), billetProt),
		ruleMsg(0, frActToTbl, 0, u32(fraTable, rtTableMain), u32(fraPriority, 101), iif("billet3"), billetProt),
		unreachableOn("billet8", 102, billetProt),
		ruleMsg(rtTableMain, frActUnreachable, 0, u32(fraTable, rtTableMain), u32(fraPriority, 100), iif("billet2"), billetProt),
		ruleMsg(rtTableMain, frActToTbl, 0, u32(fraTable, rtTableMain), u32(fraPriority, 100), billetProt),
		fromRange(unreachableOn("billet5", 101, billetProt), netip.MustParsePrefix("172.31.5.0/24"))}, nil)
	if err != nil {
		t.Fatal(err)
	}

	if o := got.Owned["billet0"]; !o.Lookup || !o.Unreachable || len(got.Owned) != 1 {
		t.Errorf("billet's own rules read as %+v, want billet0's two alone", got.Owned)
	}

	// A NAME THAT DOES NOT READ is could-not-tell.
	for _, name := range []string{"billet1", "\x00", "a\x00b\x00"} {
		if _, err := judgeBridgeRules([]nlMessage{ruleMsg(0, frActToTbl, 0, ruleAttr{fraIifname, []byte(name)})},
			nil); err == nil || !strings.Contains(err.Error(), "input device") {
			t.Errorf("an input device %q read as %v", name, err)
		}
	}
}

// withDst is msg selecting a destination: its header's destination length and its FRA_DST.
func withDst(msg nlMessage, dst string, bits uint8) nlMessage {
	data := append([]byte(nil), msg.data...)
	data[1] = bits
	b := netip.MustParseAddr(dst).As4()

	return nlMessage{kind: msg.kind, data: appendAttrs(data, []ruleAttr{{1, b[:]}})}
}

// BILLET'S OWN RULES FOR A BRIDGE WHOSE DEVICE IS GONE ARE STILL BILLET'S, so they come off; the kernel
// marks them detached, and they match nothing meanwhile.
func TestBilletsRulesForAGoneBridgeAreStillNamed(t *testing.T) {
	t.Parallel()

	iif := func(name string) ruleAttr { return ruleAttr{fraIifname, []byte(name + "\x00")} }

	got, err := judgeBridgeRules([]nlMessage{localRule,
		ruleMsg(rtTableMain, frActToTbl, fibRuleIifDetached, u32(fraTable, rtTableMain), u32(fraPriority, 100),
			iif("oldbr"), billetProt),
		ruleMsg(0, frActUnreachable, fibRuleIifDetached, u32(fraTable, 0), u32(fraPriority, 101), iif("oldbr"),
			billetProt),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	if o := got.Owned["oldbr"]; !o.Lookup || !o.Unreachable {
		t.Errorf("billet's rules for a gone bridge read as %+v, want both named", got.Owned)
	}
}
