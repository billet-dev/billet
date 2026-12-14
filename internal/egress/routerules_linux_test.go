package egress

import (
	"encoding/binary"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/billet-dev/billet/internal/workspacenet"
)

// ruleAttr is one attribute of a crafted rule or route message.
type ruleAttr struct {
	kind  uint16
	value []byte
}

// u32 is an attribute's 32-bit value.
func u32(kind uint16, v uint32) ruleAttr {
	b := make([]byte, 4)
	binary.NativeEndian.PutUint32(b, v)

	return ruleAttr{kind, b}
}

// proto is a rule's FRA_PROTOCOL, one byte.
func proto(p uint8) ruleAttr { return ruleAttr{fraProtocol, []byte{p}} }

// appendAttrs appends attrs to data as rtnetlink writes them, each padded to four bytes.
func appendAttrs(data []byte, attrs []ruleAttr) []byte {
	for _, a := range attrs {
		n := syscall.SizeofRtAttr + len(a.value)
		head := make([]byte, syscall.SizeofRtAttr)
		binary.NativeEndian.PutUint16(head[0:2], uint16(n))
		binary.NativeEndian.PutUint16(head[2:4], a.kind)
		data = append(data, head...)
		data = append(data, a.value...)
		data = append(data, make([]byte, align4(n)-n)...)
	}

	return data
}

// ruleMsg is a rule dump message as rtnetlink writes one: a fib_rule_hdr, then its attributes.
func ruleMsg(table, action uint8, flags uint32, attrs ...ruleAttr) nlMessage {
	data := make([]byte, fibRuleHdrLen)
	data[0], data[4], data[7] = syscall.AF_INET, table, action
	binary.NativeEndian.PutUint32(data[8:12], flags)

	return nlMessage{kind: syscall.RTM_NEWRULE, data: appendAttrs(data, attrs)}
}

// fromRange is msg selecting src as its source: its header's source length and its FRA_SRC, as the
// kernel writes a rule's source.
func fromRange(msg nlMessage, src netip.Prefix) nlMessage {
	data := append([]byte(nil), msg.data...)
	data[2] = uint8(src.Bits())
	b := src.Addr().As4()

	return nlMessage{kind: msg.kind, data: appendAttrs(data, []ruleAttr{{fraSrc, b[:]}})}
}

// The workspace range billet's rules route, and another.
var (
	billetRange = netip.MustParsePrefix("10.231.0.0/18")
	otherRange  = netip.MustParsePrefix("10.232.0.0/18")
	billetProt  = proto(workspacenet.RouteProtocol)
)

// The rules a host holds, as its kernel writes them (#2088): the local table's lookup, billet's two,
// and a VPN's after them.
var (
	localRule = ruleMsg(rtTableLocal, frActToTbl, fibRulePermanent, u32(fraTable, rtTableLocal),
		u32(fraSuppressPrefixlen, noSuppress), proto(2))
	billetMain = fromRange(ruleMsg(rtTableMain, frActToTbl, 0, u32(fraTable, rtTableMain),
		u32(fraSuppressPrefixlen, noSuppress), billetProt, u32(fraPriority, workspacenet.RoutePref)), billetRange)
	billetUnreachable = fromRange(ruleMsg(0, frActUnreachable, 0, u32(fraTable, 0), u32(fraSuppressPrefixlen, noSuppress),
		billetProt, u32(fraPriority, workspacenet.UnreachablePref)), billetRange)
	vpnRule = ruleMsg(0, frActToTbl, 0x2, u32(fraTable, 65743), u32(fraSuppressPrefixlen, noSuppress),
		u32(fraPriority, 32765), u32(fraFwmark, 0x100cf), u32(fraFwmask, 0xffffffff))
)

// BILLET'S RULES ARE PROVED ONLY AS IT WRITES THEM, WITH NOTHING BUT THE LOCAL TABLE'S PLAIN LOOKUP AHEAD
// (#2088): a rule ahead of them, another at their priority, or one of theirs that matches more narrowly
// or otherwise (an inversion, a mark, an interface, a suppression, another manager's protocol, another
// range than the other's) decides a guest's packet some other way.
func TestBilletsRouteRulesAreProvedOnlyAsItWritesThem(t *testing.T) {
	t.Parallel()

	// local is a rule at pref looking in the local table, changed by extra.
	local := func(pref uint32, action uint8, extra ...ruleAttr) nlMessage {
		attrs := append([]ruleAttr{u32(fraTable, rtTableLocal), u32(fraSuppressPrefixlen, noSuppress)}, extra...)
		if pref != 0 {
			attrs = append(attrs, u32(fraPriority, pref))
		}

		return ruleMsg(rtTableLocal, action, 0, attrs...)
	}

	// ours is billet's lookup or unreachable rule at pref from src, as written but for what is changed.
	ours := func(action, table uint8, pref uint32, flags uint32, src netip.Prefix, prot ruleAttr, extra ...ruleAttr) nlMessage {
		attrs := append([]ruleAttr{u32(fraTable, uint32(table)), u32(fraPriority, pref), prot}, extra...)

		return fromRange(ruleMsg(table, action, flags, attrs...), src)
	}

	lookup := func(flags uint32, src netip.Prefix, prot ruleAttr, extra ...ruleAttr) nlMessage {
		return ours(frActToTbl, rtTableMain, workspacenet.RoutePref, flags, src, prot, extra...)
	}

	for name, c := range map[string]struct {
		msgs              []nlMessage
		proved            bool
		main, unreachable bool
		blocked           string
	}{
		"as written, a VPN's after": {
			msgs: []nlMessage{localRule, billetMain, billetUnreachable, vpnRule}, proved: true, main: true, unreachable: true,
		},
		"none": {msgs: []nlMessage{localRule, vpnRule}},
		"no lookup of local": {
			msgs: []nlMessage{billetMain, billetUnreachable}, main: true, unreachable: true,
			blocked: "no lookup of the local table",
		},
		"no lookup of local, none of billet's rules yet": {
			msgs: []nlMessage{local(100, frActToTbl), vpnRule}, blocked: "no lookup of the local table",
		},
		"the lookup alone":           {msgs: []nlMessage{localRule, billetMain, vpnRule}, main: true},
		"the unreachable rule alone": {msgs: []nlMessage{localRule, billetUnreachable}, unreachable: true},
		"a plain lookup of local at priority 50": {
			msgs: []nlMessage{localRule, local(50, frActToTbl), billetMain, billetUnreachable}, main: true,
			unreachable: true, blocked: "priority 50 decides before",
		},
		"a lookup of local with a mark at priority 0": {
			msgs: []nlMessage{local(0, frActToTbl, u32(fraFwmark, 1), u32(fraFwmask, 0xffffffff)), billetMain,
				billetUnreachable},
			main: true, unreachable: true, blocked: "priority 0 decides before",
		},
		"a lookup of local from a range at priority 0": {
			msgs: []nlMessage{fromRange(local(0, frActToTbl), otherRange), billetMain, billetUnreachable},
			main: true, unreachable: true, blocked: "priority 0 decides before",
		},
		"a lookup of local on one interface at priority 0": {
			msgs: []nlMessage{local(0, frActToTbl, ruleAttr{3, []byte("bw-0\x00")}), billetMain, billetUnreachable},
			main: true, unreachable: true, blocked: "priority 0 decides before",
		},
		"an unreachable rule at priority 0": {
			msgs: []nlMessage{local(0, frActUnreachable), billetMain, billetUnreachable}, main: true, unreachable: true,
			blocked: "priority 0 decides before",
		},
		"another table's lookup at priority 0": {
			msgs: []nlMessage{ruleMsg(100, frActToTbl, 0, u32(fraTable, 100)), billetMain, billetUnreachable},
			main: true, unreachable: true, blocked: "priority 0 decides before",
		},
		"billet's two rules for two ranges": {
			msgs: []nlMessage{localRule, billetMain, ours(frActUnreachable, 0, workspacenet.UnreachablePref, 0, otherRange, billetProt)},
			main: true, blocked: "holds priority 99",
		},
		"billet's lookup inverted": {
			msgs:        []nlMessage{localRule, lookup(0x2, billetRange, billetProt), billetUnreachable},
			unreachable: true, blocked: "holds priority 98",
		},
		"billet's lookup in another table": {
			msgs: []nlMessage{localRule, ours(frActToTbl, 100, workspacenet.RoutePref, 0, billetRange, billetProt),
				billetUnreachable},
			unreachable: true, blocked: "holds priority 98",
		},
		"billet's lookup on one interface": {
			msgs: []nlMessage{localRule, lookup(0, billetRange, billetProt, ruleAttr{3, []byte("bw-0\x00")}),
				billetUnreachable},
			unreachable: true, blocked: "holds priority 98",
		},
		"billet's lookup with a mark": {
			msgs: []nlMessage{localRule, lookup(0, billetRange, billetProt, u32(fraFwmark, 1), u32(fraFwmask, 0xffffffff)),
				billetUnreachable},
			unreachable: true, blocked: "holds priority 98",
		},
		"billet's lookup suppressing its default": {
			msgs:        []nlMessage{localRule, lookup(0, billetRange, billetProt, u32(fraSuppressPrefixlen, 0)), billetUnreachable},
			unreachable: true, blocked: "holds priority 98",
		},
		"billet's lookup by another manager": {
			msgs:        []nlMessage{localRule, lookup(0, billetRange, proto(4)), billetUnreachable},
			unreachable: true, blocked: "holds priority 98",
		},
		"billet's unreachable rule a blackhole": {
			msgs: []nlMessage{localRule, billetMain, ours(6, 0, workspacenet.UnreachablePref, 0, billetRange, billetProt)},
			main: true, blocked: "holds priority 99",
		},
	} {
		got, err := judgeRules(c.msgs)
		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		if got.Proved() != c.proved || got.Main != c.main || got.Unreachable != c.unreachable ||
			(c.blocked == "") != (got.Blocked == "") || !strings.Contains(got.Blocked, c.blocked) {
			t.Errorf("%s: read as %+v (proved %v), want main %v, unreachable %v, blocked %q", name, got, got.Proved(),
				c.main, c.unreachable, c.blocked)
		}

		// CONTESTED ONLY BY ANOTHER RULE AT BILLET'S OWN PRIORITY, which a delete could take for billet's.
		if want := strings.Contains(c.blocked, "holds priority"); got.Contested != want {
			t.Errorf("%s: contested %v, want %v", name, got.Contested, want)
		}

		// THE RANGE THEY ROUTE, read from billet's own.
		if want := (c.main || c.unreachable); got.Source.IsValid() != want || (want && got.Source != billetRange) {
			t.Errorf("%s: the range read as %v", name, got.Source)
		}
	}

	// A RULE THAT DOES NOT READ IS COULD-NOT-TELL, never a rule left out.
	for name, c := range map[string]struct {
		msg  nlMessage
		want string
	}{
		"shorter than its header": {nlMessage{kind: syscall.RTM_NEWRULE, data: []byte{syscall.AF_INET, 0, 0}}, "shorter than its header"},
		"a priority of one byte":  {ruleMsg(rtTableMain, frActToTbl, 0, ruleAttr{fraPriority, []byte{98}}), "is not a number"},
		"a protocol of four bytes": {ruleMsg(rtTableMain, frActToTbl, 0, u32(fraProtocol, workspacenet.RouteProtocol)),
			"protocol is not one byte"},
	} {
		if _, err := judgeRules([]nlMessage{localRule, c.msg, billetMain, billetUnreachable}); err == nil ||
			!strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: read as %v, want refused saying %q", name, err, c.want)
		}
	}
}

// routeMsg is a crafted IPv4 route dump message: of dstLen, kind (RTN_*), in table, with attrs, its
// header's table COMPAT past 255 as the kernel writes one.
func routeMsg(dstLen uint8, kind uint8, table uint32, attrs ...ruleAttr) nlMessage {
	data := make([]byte, syscall.SizeofRtMsg)
	data[0], data[1], data[7] = syscall.AF_INET, dstLen, kind
	data[4] = syscall.RT_TABLE_COMPAT

	if table < 256 {
		data[4] = uint8(table)
	}

	return nlMessage{kind: syscall.RTM_NEWROUTE, data: appendAttrs(data, append([]ruleAttr{u32(syscall.RTA_TABLE, table)}, attrs...))}
}

// addr4 is an IPv4 address attribute.
func addr4(kind uint16, a string) ruleAttr {
	b := netip.MustParseAddr(a).As4()

	return ruleAttr{kind, b[:]}
}

// THE LOCAL TABLE DECIDES BEFORE BILLET'S RULES, so a unicast route there is one more way out (#2088):
// one through a gateway, one direct, a default through a device; the kernel's own entries (local and
// broadcast addresses) and main's default are not.
func TestALocalUnicastRouteIsFound(t *testing.T) {
	t.Parallel()

	own := routeMsg(32, syscall.RTN_LOCAL, rtTableLocal, addr4(syscall.RTA_DST, "192.0.2.10"))
	broadcast := routeMsg(32, syscall.RTN_BROADCAST, rtTableLocal, addr4(syscall.RTA_DST, "192.0.2.255"))
	mainVia := routeMsg(0, syscall.RTN_UNICAST, rtTableMain, addr4(syscall.RTA_GATEWAY, "192.0.2.1"))
	direct := routeMsg(24, syscall.RTN_UNICAST, rtTableLocal, addr4(syscall.RTA_DST, "198.51.100.0"),
		u32(syscall.RTA_OIF, 2))
	localVia := routeMsg(24, syscall.RTN_UNICAST, rtTableLocal, addr4(syscall.RTA_DST, "203.0.113.0"),
		addr4(syscall.RTA_GATEWAY, "192.0.2.1"))
	localDefault := routeMsg(0, syscall.RTN_UNICAST, rtTableLocal, u32(syscall.RTA_OIF, 9))

	for name, c := range map[string]struct {
		msgs []nlMessage
		want bool
	}{
		"the kernel's own and main's default": {msgs: []nlMessage{own, broadcast, mainVia}},
		"a direct route in local":             {msgs: []nlMessage{own, direct, mainVia}, want: true},
		"a route through a gateway in local":  {msgs: []nlMessage{own, localVia, mainVia}, want: true},
		"a default through a device in local": {msgs: []nlMessage{own, localDefault, mainVia}, want: true},
	} {
		got, err := localUnicastRoutes(c.msgs)
		if err != nil || got != c.want {
			t.Errorf("%s: read as %v (%v), want %v", name, got, err, c.want)
		}
	}
}

// A NEXTHOP OBJECT MAKES EVERY TABLE'S VIEW UNKNOWN, AND ITS NETWORK REFUSED A NARROWED GUEST (#2088): its
// gateway and device are in the object, which this does not read, so whether it reaches its network
// directly, or by a tunnel, is not known; the narrow view refuses it rather than becoming unknown, which
// would leave a narrowed guest's refusal as it was while it is there.
func TestANexthopObjectIsRefusedANarrowedGuestWhateverItIs(t *testing.T) {
	t.Parallel()

	lan := routeMsg(24, syscall.RTN_UNICAST, rtTableMain, addr4(syscall.RTA_DST, "192.0.2.0"), u32(syscall.RTA_OIF, 2))

	for _, table := range []uint32{65743, rtTableMain} {
		nh := routeMsg(24, syscall.RTN_UNICAST, table, addr4(syscall.RTA_DST, "198.51.100.0"), u32(rtaNHID, 7))

		got, err := tableRoutesOf([]nlMessage{lan, nh}, nil)
		if err != nil {
			t.Fatalf("table %d: %v", table, err)
		}

		if got.allErr == nil {
			t.Errorf("table %d: every table's view read whole through a nexthop object", table)
		}

		if want := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.0/24")}; !slices.Equal(got.narrow, want) {
			t.Errorf("table %d: the narrow view read as %v, want %v", table, got.narrow, want)
		}
	}
}

// A GUEST ROUTED BY MAIN IS REFUSED EVERY TABLE'S NETWORKS BUT A TUNNEL'S (#2088): a network another
// table reaches only by devices the link dump names as neither Ethernet nor loopback (a VPN's /32 on its
// tun) is left out, since a packet routed by main never takes it and the host's rules drop one leaving
// by such a device. One another table reaches by Ethernet is refused, since a rule put ahead of billet's
// could send a guest there; so is one by a device the dump does not name, one by a tunnel and Ethernet
// both, and one of main's whatever its device.
func TestANarrowedGuestIsRefusedEveryTablesNetworksButATunnels(t *testing.T) {
	t.Parallel()

	kinds := map[int32]linkKind{
		1: {name: "lo", arphrd: syscall.ARPHRD_LOOPBACK}, 2: {name: "eno2np1", arphrd: syscall.ARPHRD_ETHER},
		9: {name: "CloudflareWARP", arphrd: syscall.ARPHRD_NONE}, 10: {name: "wg0", arphrd: syscall.ARPHRD_NONE},
	}
	route := func(dst string, bits uint8, table uint32, attrs ...ruleAttr) nlMessage {
		return routeMsg(bits, syscall.RTN_UNICAST, table, append([]ruleAttr{addr4(syscall.RTA_DST, dst)}, attrs...)...)
	}

	for name, c := range map[string]struct {
		route   nlMessage
		refused bool
	}{
		"a VPN's /32 on its tun":                       {route: route("172.66.3.170", 32, 65743, u32(syscall.RTA_OIF, 9))},
		"another table's network by Ethernet":          {route: route("45.12.7.0", 24, 100, u32(syscall.RTA_OIF, 2)), refused: true},
		"another table's network by loopback":          {route: route("45.12.8.0", 24, 100, u32(syscall.RTA_OIF, 1)), refused: true},
		"another table's network by an unnamed device": {route: route("45.12.9.0", 24, 100, u32(syscall.RTA_OIF, 42)), refused: true},
		"another table's network by no device":         {route: route("45.12.10.0", 24, 100), refused: true},
		"a tunnel and Ethernet both, directly": {
			route: route("45.12.11.0", 24, 100, hops(9, 2)), refused: true,
		},
		"main's network by a tun": {route: route("45.12.12.0", 24, rtTableMain, u32(syscall.RTA_OIF, 9)), refused: true},
		"two tunnels, directly": {
			route: route("45.12.13.0", 24, 100, ruleAttr{syscall.RTA_MULTIPATH, slices.Concat(nextHop(9, false), nextHop(10, false))}),
		},
		"a tunnel directly, Ethernet through a gateway": {
			route: route("45.12.14.0", 24, 100, ruleAttr{syscall.RTA_MULTIPATH, slices.Concat(nextHop(9, false), nextHop(2, true))}),
		},
	} {
		got, err := tableRoutesOf([]nlMessage{c.route}, kinds)
		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		if len(got.all) != 1 {
			t.Errorf("%s: every table's read as %v, want the route", name, got.all)

			continue
		}

		if refused := slices.Contains(got.narrow, got.all[0]); refused != c.refused {
			t.Errorf("%s: refused a guest routed by main %v, want %v", name, refused, c.refused)
		}
	}
}

// nextHop is one struct rtnexthop by index, through a gateway or directly.
func nextHop(index int32, gateway bool) []byte {
	var body []byte

	if gateway {
		body = make([]byte, 8)
		binary.NativeEndian.PutUint16(body[0:2], 8)
		binary.NativeEndian.PutUint16(body[2:4], syscall.RTA_GATEWAY)
		copy(body[4:8], []byte{192, 0, 2, 1})
	}

	h := make([]byte, 8)
	binary.NativeEndian.PutUint16(h[0:2], uint16(8+len(body)))
	binary.NativeEndian.PutUint32(h[4:8], uint32(index))

	return slices.Concat(h, body)
}
