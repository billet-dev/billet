package egress

import (
	"encoding/binary"
	"slices"
	"syscall"
	"testing"
)

// routeMsg is a crafted IPv4 route dump message: a default (dst_len 0) or not, in table, unicast,
// with attrs.
func routeMsg(dstLen uint8, table uint32, attrs ...ruleAttr) nlMessage {
	data := make([]byte, syscall.SizeofRtMsg)
	data[0], data[1], data[7] = syscall.AF_INET, dstLen, syscall.RTN_UNICAST
	data[4] = syscall.RT_TABLE_COMPAT

	if table < 256 {
		data[4] = uint8(table)
	}

	attrs = append([]ruleAttr{u32(syscall.RTA_TABLE, table)}, attrs...)

	return nlMessage{kind: syscall.RTM_NEWROUTE, data: appendAttrs(data, attrs)}
}

// linkMsg is a crafted link dump message: a device's index, hardware type and name.
func linkMsg(index int32, arphrd uint16, name string) nlMessage {
	data := make([]byte, 16)
	binary.NativeEndian.PutUint16(data[2:4], arphrd)
	binary.NativeEndian.PutUint32(data[4:8], uint32(index))

	return nlMessage{kind: syscall.RTM_NEWLINK, data: appendAttrs(data, []ruleAttr{{syscall.IFLA_IFNAME, []byte(name + "\x00")}})}
}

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

// THE MAIN TABLE'S DEFAULT ROUTE IS WHERE A GUEST ROUTED BY MAIN LEAVES, AND ONLY AN ETHERNET DEVICE
// LETS IT OUT (#2088): a VPN's default in a table of its own is not main's, a multipath default leaves
// by every hop, a tunnel (ARPHRD_NONE) is no Ethernet device, and a device the link dump does not name
// is could-not-tell.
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
				routeMsg(0, syscall.RT_TABLE_MAIN, u32(syscall.RTA_OIF, 2)),
				routeMsg(0, 65743, u32(syscall.RTA_OIF, 9)),
				routeMsg(24, syscall.RT_TABLE_MAIN, u32(syscall.RTA_OIF, 9)),
			},
			devices: []string{"eno2np1"}, ethernet: true,
		},
		"multipath by two uplinks": {
			routes:  []nlMessage{routeMsg(0, syscall.RT_TABLE_MAIN, hops(2, 3))},
			devices: []string{"eno2np1", "eno1"}, ethernet: true,
		},
		"by a tunnel in main": {
			routes:  []nlMessage{routeMsg(0, syscall.RT_TABLE_MAIN, u32(syscall.RTA_OIF, 9))},
			devices: []string{"CloudflareWARP"},
		},
		"no default in main": {
			routes: []nlMessage{routeMsg(0, 65743, u32(syscall.RTA_OIF, 9))},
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

	if _, err := mainExitOf([]int32{7}, kinds); err == nil {
		t.Error("a default route by a device the link dump does not name read")
	}
}
