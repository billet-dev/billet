package egress

import (
	"encoding/binary"
	"errors"
	"fmt"
	"syscall"
)

// ReadMainExit reads the main table's default routes and the devices they leave by, over rtnetlink.
// No default route in main is an exit by nothing: a guest routed by main reaches nothing beyond the
// host's own networks.
func ReadMainExit() (MainExit, error) {
	routes, err := nlDump(syscall.RTM_GETROUTE, syscall.AF_INET, routesWhat)
	if err != nil {
		return MainExit{}, err
	}

	indexes, err := mainDefaultIndexes(routes)
	if err != nil {
		return MainExit{}, err
	}

	links, err := nlDump(syscall.RTM_GETLINK, syscall.AF_UNSPEC, "this host's devices")
	if err != nil {
		return MainExit{}, err
	}

	kinds, err := linkKinds(links)
	if err != nil {
		return MainExit{}, err
	}

	return mainExitOf(indexes, kinds)
}

// mainExitOf names each device of indexes and says whether every one is Ethernet; one the link dump
// did not name is could-not-tell.
func mainExitOf(indexes []int32, kinds map[int32]linkKind) (MainExit, error) {
	out := MainExit{Ethernet: len(indexes) > 0}

	for _, i := range indexes {
		k, ok := kinds[i]
		if !ok {
			return MainExit{}, fmt.Errorf("egress: the main table's default route leaves by device %d, which this "+
				"host's devices do not name", i)
		}

		out.Devices = append(out.Devices, k.name)
		out.Ethernet = out.Ethernet && k.arphrd == syscall.ARPHRD_ETHER
	}

	return out, nil
}

// mainDefaultIndexes is every device index the main table's IPv4 default routes leave by, and its
// catch-alls (a full-tunnel VPN's 0.0.0.0/1 and 128.0.0.0/1, which win over the default), each next hop's
// of a multipath one.
func mainDefaultIndexes(msgs []nlMessage) ([]int32, error) {
	var out []int32

	for i := range msgs {
		data := msgs[i].data
		if msgs[i].kind != syscall.RTM_NEWROUTE {
			continue
		}

		if len(data) < syscall.SizeofRtMsg {
			return nil, errors.New("egress: a route that is shorter than its header")
		}

		family, dstLen, table, kind := data[0], data[1], uint32(data[4]), data[7]
		if family != syscall.AF_INET || dstLen > 1 || kind != syscall.RTN_UNICAST {
			continue
		}

		attrs, err := nlAttrs(data[syscall.SizeofRtMsg:])
		if err != nil {
			return nil, fmt.Errorf("egress: read a route's attributes: %w", err)
		}

		var (
			oifs    []int32
			nexthop bool
		)

		for _, a := range attrs {
			switch a.kind {
			case syscall.RTA_TABLE:
				if len(a.value) != 4 {
					return nil, errors.New("egress: a route's table is not a number")
				}

				table = binary.NativeEndian.Uint32(a.value)
			case syscall.RTA_OIF:
				if len(a.value) != 4 {
					return nil, errors.New("egress: a route's device is not a number")
				}

				oifs = append(oifs, int32(binary.NativeEndian.Uint32(a.value)))
			case syscall.RTA_MULTIPATH:
				hops, err := hopIndexes(a.value)
				if err != nil {
					return nil, err
				}

				oifs = append(oifs, hops...)
			case rtaNHID:
				nexthop = true
			}
		}

		if table != syscall.RT_TABLE_MAIN {
			continue
		}

		// A NEXTHOP OBJECT NAMES ITS DEVICE IN THE OBJECT, which this does not read: could-not-tell, never
		// a default that leaves by nothing.
		if nexthop {
			return nil, errors.New("egress: the main table's default route goes through a nexthop object, whose " +
				"device this node does not read")
		}

		out = append(out, oifs...)
	}

	return out, nil
}

// hopIndexes is the device index of every next hop of an RTA_MULTIPATH value.
func hopIndexes(b []byte) ([]int32, error) {
	const hopHeader = 8 // struct rtnexthop: length, flags, hops, ifindex.

	var out []int32

	for len(b) > 0 {
		if len(b) < hopHeader {
			return nil, errors.New("egress: a multipath route's next hop is shorter than its header")
		}

		n := int(binary.NativeEndian.Uint16(b[0:2]))
		if n < hopHeader || n > len(b) {
			return nil, errors.New("egress: a multipath route's next hop does not fit its route")
		}

		out = append(out, int32(binary.NativeEndian.Uint32(b[4:8])))
		b = b[min(align4(n), len(b)):]
	}

	return out, nil
}

// linkKind is a device's name and its hardware type (ARPHRD_*).
type linkKind struct {
	name   string
	arphrd uint16
}

// linkKinds reads a link dump: each device's index, name and hardware type.
func linkKinds(msgs []nlMessage) (map[int32]linkKind, error) {
	const ifinfomsgLen = 16 // struct ifinfomsg: family, pad, type, index, flags, change.

	out := map[int32]linkKind{}

	for i := range msgs {
		data := msgs[i].data
		if msgs[i].kind != syscall.RTM_NEWLINK {
			continue
		}

		if len(data) < ifinfomsgLen {
			return nil, errors.New("egress: a device that is shorter than its header")
		}

		k := linkKind{arphrd: binary.NativeEndian.Uint16(data[2:4])}
		index := int32(binary.NativeEndian.Uint32(data[4:8]))

		attrs, err := nlAttrs(data[ifinfomsgLen:])
		if err != nil {
			return nil, fmt.Errorf("egress: read a device's attributes: %w", err)
		}

		for _, a := range attrs {
			if a.kind == syscall.IFLA_IFNAME {
				k.name = string(trimNUL(a.value))
			}
		}

		out[index] = k
	}

	return out, nil
}

// trimNUL is b up to its first NUL, as the kernel ends a name.
func trimNUL(b []byte) []byte {
	for i, c := range b {
		if c == 0 {
			return b[:i]
		}
	}

	return b
}
