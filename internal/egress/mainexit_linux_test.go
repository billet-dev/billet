package egress

import (
	"encoding/binary"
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

// THE MAIN TABLE'S DEFAULT ROUTE IS WHERE A GUEST ROUTED BY MAIN LEAVES, AND ONLY AN ETHERNET DEVICE
// LETS IT OUT (#2088): a VPN's default in a table of its own is not main's, a multipath default leaves
// by every hop and is Ethernet only if every one is, a tunnel (ARPHRD_NONE) is no Ethernet device, and a
// device the link dump does not name, or a default through a nexthop object this does not read, is
// could-not-tell.
func TestTheMainTablesExitIsReadFromItsDefaultRoutes(t *testing.T) {
	t.Parallel()

	links := []nlMessage{
		linkMsg(2, syscall.ARPHRD_ETHER, "eno2np1"), linkMsg(3, syscall.ARPHRD_ETHER, "eno1"),
		linkMsg(9, syscall.ARPHRD_NONE, "CloudflareWARP"),
	}

	kinds, err := linkKinds(links)
	if err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		routes   []nlMessage
		devices  []string
		ethernet bool
	}{
		"by the uplink, a VPN's default in its own table": {
			routes: []nlMessage{
				mainDefault(syscall.RT_TABLE_MAIN, u32(syscall.RTA_OIF, 2)),
				mainDefault(65743, u32(syscall.RTA_OIF, 9)),
				routeMsg(24, syscall.RTN_UNICAST, syscall.RT_TABLE_MAIN, u32(syscall.RTA_OIF, 9)),
			},
			devices: []string{"eno2np1"}, ethernet: true,
		},
		"multipath by two uplinks": {
			routes:  []nlMessage{mainDefault(syscall.RT_TABLE_MAIN, hops(2, 3))},
			devices: []string{"eno2np1", "eno1"}, ethernet: true,
		},
		"multipath by an uplink and a tunnel": {
			routes:  []nlMessage{mainDefault(syscall.RT_TABLE_MAIN, hops(9, 2))},
			devices: []string{"CloudflareWARP", "eno2np1"},
		},
		"by the uplink, a full-tunnel VPN's catch-alls in main": {
			routes: []nlMessage{
				mainDefault(syscall.RT_TABLE_MAIN, u32(syscall.RTA_OIF, 2)),
				routeMsg(1, syscall.RTN_UNICAST, syscall.RT_TABLE_MAIN, u32(syscall.RTA_OIF, 9)),
				routeMsg(1, syscall.RTN_UNICAST, syscall.RT_TABLE_MAIN, addr4(syscall.RTA_DST, "128.0.0.0"), u32(syscall.RTA_OIF, 9)),
			},
			devices: []string{"eno2np1", "CloudflareWARP", "CloudflareWARP"},
		},
		"by a tunnel in main": {
			routes:  []nlMessage{mainDefault(syscall.RT_TABLE_MAIN, u32(syscall.RTA_OIF, 9))},
			devices: []string{"CloudflareWARP"},
		},
		"no default in main": {
			routes: []nlMessage{mainDefault(65743, u32(syscall.RTA_OIF, 9))},
		},
	} {
		indexes, err := mainDefaultIndexes(c.routes)
		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		got, err := mainExitOf(indexes, kinds)
		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		if !slices.Equal(got.Devices, c.devices) || got.Ethernet != c.ethernet {
			t.Errorf("%s: read as %+v, want devices %v, Ethernet %v", name, got, c.devices, c.ethernet)
		}
	}

	if _, err := mainExitOf([]int32{7}, kinds); err == nil || !strings.Contains(err.Error(), "do not name") {
		t.Errorf("a default route by a device the link dump does not name read as %v", err)
	}

	nexthop := []nlMessage{
		mainDefault(syscall.RT_TABLE_MAIN, u32(syscall.RTA_OIF, 2)),
		mainDefault(syscall.RT_TABLE_MAIN, u32(rtaNHID, 5)),
	}
	if _, err := mainDefaultIndexes(nexthop); err == nil || !strings.Contains(err.Error(), "nexthop object") {
		t.Errorf("a default route through a nexthop object read as %v", err)
	}
}
