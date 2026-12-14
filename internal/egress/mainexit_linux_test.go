package egress

import (
	"encoding/binary"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// linkMsg is a crafted link dump message: a device's index, hardware type and name.
func linkMsg(index int32, arphrd uint16, name string) nlMessage {
	data := make([]byte, 16)
	binary.NativeEndian.PutUint16(data[2:4], arphrd)
	binary.NativeEndian.PutUint32(data[4:8], uint32(index))

	return nlMessage{kind: syscall.RTM_NEWLINK, data: appendAttrs(data, []ruleAttr{{syscall.IFLA_IFNAME, []byte(name + "\x00")}})}
}

// hops is an RTA_MULTIPATH value of one next hop per index.
func hops(indexes ...int32) ruleAttr {
	var b []byte

	for _, i := range indexes {
		hop := make([]byte, 8)
		binary.NativeEndian.PutUint16(hop[0:2], 8)
		binary.NativeEndian.PutUint32(hop[4:8], uint32(i))
		b = append(b, hop...)
	}

	return ruleAttr{syscall.RTA_MULTIPATH, b}
}

// mainDefault is a default route in table by attrs.
func mainDefault(table uint32, attrs ...ruleAttr) nlMessage {
	return routeMsg(0, syscall.RTN_UNICAST, table, attrs...)
}

// THE MAIN TABLE'S WAY OUT IS WHERE A GUEST ROUTED BY MAIN LEAVES, AND ONLY ETHERNET LETS IT OUT (#2088):
// a VPN's default in a table of its own is not main's; a multipath default leaves by every hop and is
// Ethernet only if every one is; a tunnel (ARPHRD_NONE) is no Ethernet device; a default, or both /1s,
// must cover every address; a default that refuses refuses every guest; a route in main to a public network
// by a tunnel is one more way out, one to an internal network none; and a device the link dump does not
// name, or a route through a nexthop object this does not read, is could-not-tell.
func TestTheMainTablesExitIsReadFromItsRoutes(t *testing.T) {
	t.Parallel()

	links := []nlMessage{
		linkMsg(1, syscall.ARPHRD_LOOPBACK, "lo"),
		linkMsg(2, syscall.ARPHRD_ETHER, "eno2np1"), linkMsg(3, syscall.ARPHRD_ETHER, "eno1"),
		linkMsg(9, syscall.ARPHRD_NONE, "CloudflareWARP"),
	}

	kinds, err := linkKinds(links)
	if err != nil {
		t.Fatal(err)
	}

	uplink := mainDefault(syscall.RT_TABLE_MAIN, u32(syscall.RTA_OIF, 2))
	half := func(dst string, oif uint32) nlMessage {
		return routeMsg(1, syscall.RTN_UNICAST, syscall.RT_TABLE_MAIN, addr4(syscall.RTA_DST, dst), u32(syscall.RTA_OIF, oif))
	}

	for name, c := range map[string]struct {
		routes  []nlMessage
		devices []string
		fit     string
		tunnels []string
	}{
		"by the uplink, a VPN's default in its own table": {
			routes:  []nlMessage{uplink, mainDefault(65743, u32(syscall.RTA_OIF, 9))},
			devices: []string{"eno2np1"},
		},
		"multipath by two uplinks": {
			routes:  []nlMessage{mainDefault(syscall.RT_TABLE_MAIN, hops(2, 3))},
			devices: []string{"eno2np1", "eno1"},
		},
		"multipath by an uplink and a tunnel": {
			routes:  []nlMessage{mainDefault(syscall.RT_TABLE_MAIN, hops(9, 2))},
			devices: []string{"CloudflareWARP", "eno2np1"}, fit: "not only Ethernet",
		},
		"by the uplink, a full-tunnel VPN's catch-alls in main": {
			routes:  []nlMessage{uplink, half("0.0.0.0", 9), half("128.0.0.0", 9)},
			devices: []string{"eno2np1", "CloudflareWARP", "CloudflareWARP"}, fit: "not only Ethernet",
		},
		"both halves by the uplink": {
			routes:  []nlMessage{half("0.0.0.0", 2), half("128.0.0.0", 2)},
			devices: []string{"eno2np1", "eno2np1"},
		},
		"one half by the uplink": {
			routes: []nlMessage{half("0.0.0.0", 2)}, devices: []string{"eno2np1"}, fit: "only part",
		},
		"a blackhole default": {
			routes:  []nlMessage{uplink, routeMsg(0, syscall.RTN_BLACKHOLE, syscall.RT_TABLE_MAIN)},
			devices: []string{"eno2np1"}, fit: "refuses",
		},
		"a public network in main by a tunnel": {
			routes: []nlMessage{uplink, routeMsg(24, syscall.RTN_UNICAST, syscall.RT_TABLE_MAIN,
				addr4(syscall.RTA_DST, "203.0.113.0"), u32(syscall.RTA_OIF, 9))},
			devices: []string{"eno2np1"}, fit: "by CloudflareWARP", tunnels: []string{"CloudflareWARP"},
		},
		"an internal network in main by a tunnel": {
			routes: []nlMessage{uplink, routeMsg(16, syscall.RTN_UNICAST, syscall.RT_TABLE_MAIN,
				addr4(syscall.RTA_DST, "10.99.0.0"), u32(syscall.RTA_OIF, 9))},
			devices: []string{"eno2np1"}, fit: "by CloudflareWARP", tunnels: []string{"CloudflareWARP"},
		},
		"a network in main by loopback": {
			routes: []nlMessage{uplink, routeMsg(8, syscall.RTN_UNICAST, syscall.RT_TABLE_MAIN,
				addr4(syscall.RTA_DST, "198.18.0.0"), u32(syscall.RTA_OIF, 1))},
			devices: []string{"eno2np1"},
		},
		"a default for one traffic class": {
			routes:  []nlMessage{withTOS(uplink, 0x10)},
			devices: []string{"eno2np1"}, fit: "only part",
		},
		"no default in main": {routes: []nlMessage{mainDefault(65743, u32(syscall.RTA_OIF, 9))}, fit: "no default"},
	} {
		read, err := mainRoutesOf(c.routes)
		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		got, err := mainExitOf(read, kinds)
		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		fit := got.Fit()
		if !slices.Equal(got.Devices, c.devices) || !slices.Equal(got.Tunnels, c.tunnels) ||
			(c.fit == "") != (fit == "") || !strings.Contains(fit, c.fit) {
			t.Errorf("%s: read as %+v, fit %q; want devices %v, tunnels %v, fit %q", name, got, fit, c.devices,
				c.tunnels, c.fit)
		}
	}

	read, err := mainRoutesOf([]nlMessage{uplink})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := mainExitOf(read, map[int32]linkKind{}); err == nil || !strings.Contains(err.Error(), "do not name") {
		t.Errorf("a default route by a device the link dump does not name read as %v", err)
	}

	if _, err := mainRoutesOf([]nlMessage{uplink, mainDefault(syscall.RT_TABLE_MAIN, u32(rtaNHID, 5))}); err == nil ||
		!strings.Contains(err.Error(), "nexthop object") {
		t.Errorf("a main route through a nexthop object read as %v", err)
	}
}

// A ROUTE INTO A STORAGE NETWORK BY ANOTHER TABLE IS FOUND, HOWEVER NARROW, WHEN IT LEAVES ANOTHER WAY
// (#2088): a mesh's /32 to one daemon inside a network main reaches by Ethernet. A per-ENI table holding
// the storage subnet by main's own device, a VPN's default in its own table, a route elsewhere, and main's
// and local's own are not; a route by a nexthop object, whose device is unread, is.
func TestARouteIntoStorageByAnotherTableIsFound(t *testing.T) {
	t.Parallel()

	storage := []interval{intervalOf(netip.MustParsePrefix("10.20.0.0/24"))}
	route := func(dst string, bits uint8, table, oif uint32) nlMessage {
		return routeMsg(bits, syscall.RTN_UNICAST, table, addr4(syscall.RTA_DST, dst), u32(syscall.RTA_OIF, oif))
	}

	base := []nlMessage{
		mainDefault(syscall.RT_TABLE_MAIN, u32(syscall.RTA_OIF, 2)), route("10.20.0.0", 24, syscall.RT_TABLE_MAIN, 3),
		route("10.20.0.5", 32, syscall.RT_TABLE_LOCAL, 3), mainDefault(65743, u32(syscall.RTA_OIF, 9)),
		route("10.30.0.0", 24, 52, 9),
	}

	for name, c := range map[string]struct {
		extra []nlMessage
		want  []string
	}{
		"nothing but main's own":           {},
		"a per-ENI table by main's device": {extra: []nlMessage{route("10.20.0.0", 24, 10001, 3)}},
		"a second ENI on the subnet, main's route by it read first": {
			extra: []nlMessage{route("10.20.0.0", 24, syscall.RT_TABLE_MAIN, 4), route("10.20.0.0", 24, 10002, 4)},
		},
		"a mesh's /32 by its tunnel": {extra: []nlMessage{route("10.20.0.7", 32, 52, 9)}, want: []string{"table 52"}},
		"a per-ENI table by another device": {
			extra: []nlMessage{route("10.20.0.0", 24, 10001, 4)}, want: []string{"table 10001"},
		},
		"a route by a nexthop object": {
			extra: []nlMessage{routeMsg(32, syscall.RTN_UNICAST, 52, addr4(syscall.RTA_DST, "10.20.0.9"),
				u32(rtaNHID, 5))},
			want: []string{"table 52"},
		},
		"a throw in main inside it": {
			extra: []nlMessage{routeMsg(28, syscall.RTN_THROW, syscall.RT_TABLE_MAIN, addr4(syscall.RTA_DST, "10.20.0.16"))},
			want:  []string{"a route of main to 10.20.0.16/28 that is not unicast"},
		},
		"a throw in main elsewhere": {
			extra: []nlMessage{routeMsg(28, syscall.RTN_THROW, syscall.RT_TABLE_MAIN, addr4(syscall.RTA_DST, "10.30.0.16"))},
		},
	} {
		got, err := storageTablesOf(append(slices.Clone(base), c.extra...), storage)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: the tables routing into storage read as %v (%v), want %v", name, got, err, c.want)
		}
	}
}

// withTOS is a route message m with its header's TOS selector set to tos.
func withTOS(m nlMessage, tos byte) nlMessage {
	data := slices.Clone(m.data)
	data[3] = tos

	return nlMessage{kind: m.kind, data: data}
}
