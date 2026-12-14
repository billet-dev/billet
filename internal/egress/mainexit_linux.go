package egress

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"syscall"

	"github.com/billet-dev/billet/internal/workspacenet"
)

// ReadMainExit reads the main table's default routes and the devices they leave by, over rtnetlink.
// No default route in main is an exit by nothing: a guest routed by main reaches nothing beyond the
// host's own networks.
func ReadMainExit() (MainExit, error) {
	routes, err := nlDump(syscall.RTM_GETROUTE, syscall.AF_INET, routesWhat)
	if err != nil {
		return MainExit{}, err
	}

	read, err := mainRoutesOf(routes)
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

	return mainExitOf(read, kinds)
}

// mainRead is what the main table's IPv4 routes say of its way out: the devices its default and its
// catch-alls (a full-tunnel VPN's 0.0.0.0/1 and 128.0.0.0/1, which win over the default) leave by, each
// next hop's of a multipath one; whether they cover every address; whether one refuses (a blackhole,
// unreachable or prohibit route); and every other unicast route's network and devices.
type mainRead struct {
	defaults []int32
	covered  bool
	refusing bool
	others   []mainRoute
}

// mainRoute is one unicast route of the main table: its network and the devices it leaves by.
type mainRoute struct {
	dst  netip.Prefix
	oifs []int32
}

// mainRoutesOf reads a route dump's main table: a route through a nexthop object, whose device is in the
// object, is could-not-tell, never a route that leaves by nothing.
func mainRoutesOf(msgs []nlMessage) (mainRead, error) {
	var (
		out            mainRead
		low, high, all bool
	)

	for i := range msgs {
		data := msgs[i].data
		if msgs[i].kind != syscall.RTM_NEWROUTE {
			continue
		}

		if len(data) < syscall.SizeofRtMsg {
			return mainRead{}, errors.New("egress: a route that is shorter than its header")
		}

		family, dstLen, table, kind := data[0], int(data[1]), uint32(data[4]), data[7]
		if family != syscall.AF_INET || dstLen > 32 {
			continue
		}

		attrs, err := nlAttrs(data[syscall.SizeofRtMsg:])
		if err != nil {
			return mainRead{}, fmt.Errorf("egress: read a route's attributes: %w", err)
		}

		var (
			oifs    []int32
			dst     = netip.IPv4Unspecified()
			nexthop bool
		)

		for _, a := range attrs {
			switch a.kind {
			case syscall.RTA_TABLE:
				if len(a.value) != 4 {
					return mainRead{}, errors.New("egress: a route's table is not a number")
				}

				table = binary.NativeEndian.Uint32(a.value)
			case syscall.RTA_DST:
				addr, ok := netip.AddrFromSlice(a.value)
				if !ok || !addr.Is4() {
					return mainRead{}, errors.New("egress: a route's destination is not an IPv4 address")
				}

				dst = addr
			case syscall.RTA_OIF:
				if len(a.value) != 4 {
					return mainRead{}, errors.New("egress: a route's device is not a number")
				}

				oifs = append(oifs, int32(binary.NativeEndian.Uint32(a.value)))
			case syscall.RTA_MULTIPATH:
				hops, err := hopIndexes(a.value)
				if err != nil {
					return mainRead{}, err
				}

				oifs = append(oifs, hops...)
			case rtaNHID:
				nexthop = true
			}
		}

		if table != syscall.RT_TABLE_MAIN {
			continue
		}

		if nexthop {
			return mainRead{}, errors.New("egress: a main table's route goes through a nexthop object, whose " +
				"device this node does not read")
		}

		prefix := netip.PrefixFrom(dst, dstLen).Masked()

		switch {
		case dstLen > 1 && kind == syscall.RTN_UNICAST:
			out.others = append(out.others, mainRoute{dst: prefix, oifs: oifs})
		case dstLen > 1:
		case kind == syscall.RTN_UNICAST:
			out.defaults = append(out.defaults, oifs...)
			all = all || dstLen == 0
			low = low || (dstLen == 1 && prefix.Addr().As4()[0] < 128)
			high = high || (dstLen == 1 && prefix.Addr().As4()[0] >= 128)
		default:
			// A DEFAULT OR A CATCH-ALL THAT REFUSES (blackhole, unreachable, prohibit) may win over one
			// that leaves, and refuses every guest whatever device the other names.
			out.refusing = true
		}
	}

	out.covered = all || (low && high)

	return out, nil
}

// mainExitOf names each device of read's default and catch-alls and says whether every one is Ethernet,
// whether they cover every address, whether one refuses, and which other route of main leaves by a device
// that is not Ethernet (nor loopback) toward a network not wholly internal: a tunnel a guest routed by
// main would reach a public address by. A device the link dump did not name is could-not-tell.
func mainExitOf(read mainRead, kinds map[int32]linkKind) (MainExit, error) {
	out := MainExit{Ethernet: len(read.defaults) > 0, Covered: read.covered, Refusing: read.refusing}

	name := func(i int32) (linkKind, error) {
		k, ok := kinds[i]
		if !ok {
			return linkKind{}, fmt.Errorf("egress: a main table's route leaves by device %d, which this host's "+
				"devices do not name", i)
		}

		return k, nil
	}

	for _, i := range read.defaults {
		k, err := name(i)
		if err != nil {
			return MainExit{}, err
		}

		out.Devices = append(out.Devices, k.name)
		out.Ethernet = out.Ethernet && k.arphrd == syscall.ARPHRD_ETHER
	}

	for _, r := range read.others {
		if whollyInternal(r.dst) {
			continue
		}

		for _, i := range r.oifs {
			k, err := name(i)
			if err != nil {
				return MainExit{}, err
			}

			if k.arphrd != syscall.ARPHRD_ETHER && k.arphrd != syscall.ARPHRD_LOOPBACK &&
				!slices.Contains(out.Tunnels, k.name) {
				out.Tunnels = append(out.Tunnels, k.name)
			}
		}
	}

	return out, nil
}

// whollyInternal says whether p lies wholly inside one of the internal ranges no guest is let into.
func whollyInternal(p netip.Prefix) bool {
	for _, raw := range workspacenet.InternalRanges() {
		r := netip.MustParsePrefix(raw)
		if r.Bits() <= p.Bits() && r.Contains(p.Addr()) {
			return true
		}
	}

	return false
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

// storageTablesOf is the tables, other than main and local, that hold a unicast route more specific than
// a default overlapping one of storage (#2088): a mesh's route to a storage daemon inside a network main
// otherwise reaches, which the host's own traffic there may take and a guest routed by main would not.
func storageTablesOf(msgs []nlMessage, storage []interval) ([]uint32, error) {
	var out []uint32

	for i := range msgs {
		data := msgs[i].data
		if msgs[i].kind != syscall.RTM_NEWROUTE {
			continue
		}

		if len(data) < syscall.SizeofRtMsg {
			return nil, errors.New("egress: a route that is shorter than its header")
		}

		family, dstLen, table, kind := data[0], int(data[1]), uint32(data[4]), data[7]
		if family != syscall.AF_INET || dstLen == 0 || dstLen > 32 || kind != syscall.RTN_UNICAST {
			continue
		}

		attrs, err := nlAttrs(data[syscall.SizeofRtMsg:])
		if err != nil {
			return nil, fmt.Errorf("egress: read a route's attributes: %w", err)
		}

		dst := netip.IPv4Unspecified()

		for _, a := range attrs {
			switch a.kind {
			case syscall.RTA_TABLE:
				if len(a.value) != 4 {
					return nil, errors.New("egress: a route's table is not a number")
				}

				table = binary.NativeEndian.Uint32(a.value)
			case syscall.RTA_DST:
				addr, ok := netip.AddrFromSlice(a.value)
				if !ok || !addr.Is4() {
					return nil, errors.New("egress: a route's destination is not an IPv4 address")
				}

				dst = addr
			}
		}

		if table == syscall.RT_TABLE_MAIN || table == syscall.RT_TABLE_LOCAL {
			continue
		}

		p := netip.PrefixFrom(dst, dstLen).Masked()
		if slices.ContainsFunc(storage, func(iv interval) bool { return iv.overlaps(p) }) && !slices.Contains(out, table) {
			out = append(out, table)
		}
	}

	return out, nil
}

// ReadStorageTables is storageTablesOf read from this host for the guard's storage networks.
func ReadStorageTables(ctx context.Context) ([]uint32, error) {
	return readStorageTables(ctx, runNft)
}

// readStorageTables reads the guard's storage networks through run, then the routes.
func readStorageTables(ctx context.Context, run runFunc) ([]uint32, error) {
	_, g, err := readGuardTable(ctx, run)
	if err != nil {
		return nil, err
	}

	storage := g.held

	routes, err := nlDump(syscall.RTM_GETROUTE, syscall.AF_INET, routesWhat)
	if err != nil {
		return nil, err
	}

	return storageTablesOf(routes, storage)
}
