package egress

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"syscall"
)

// linkRoutes is every IPv4 network this host reaches directly by a route of its own (#1320), in
// every routing table, read from the kernel over rtnetlink: an address given as a /32 with a link
// route beside it, a point-to-point peer, or a network a policy-routing table reaches on a link,
// is on the host's network though no interface's mask says so.
func linkRoutes() ([]netip.Prefix, error) {
	msgs, err := nlDump(syscall.RTM_GETROUTE, syscall.AF_INET, routesWhat)
	if err != nil {
		return nil, err
	}

	return routesOf(msgs)
}

// narrowLinkRoutes is what a guest routed by main is refused of linkRoutes (#2088): every table's but
// a network another table reaches only by a tunnel (a VPN's /32s on its tun), which a guest routed by
// main never reaches, since main is where its packets go and the host's rules drop any that would
// leave by a device that is not Ethernet. A network another table reaches by Ethernet is refused,
// since a rule put ahead of billet's could send a guest there by it.
func narrowLinkRoutes() ([]netip.Prefix, error) {
	r, err := readTableRoutes()
	if err != nil {
		return nil, err
	}

	return r.narrow, nil
}

// ReadNarrowRoutes is narrowLinkRoutes, for billet check: what a guest routed by main is refused of the
// host's routes, read as the node reads it at a launch.
func ReadNarrowRoutes() ([]netip.Prefix, error) { return narrowLinkRoutes() }

// readTableRoutes reads this host's routes and links once, for the narrow view, judging each route's
// devices by the link dump.
func readTableRoutes() (hostRoutes, error) {
	msgs, err := nlDump(syscall.RTM_GETROUTE, syscall.AF_INET, routesWhat)
	if err != nil {
		return hostRoutes{}, err
	}

	links, err := nlDump(syscall.RTM_GETLINK, syscall.AF_UNSPEC, "this host's devices")
	if err != nil {
		return hostRoutes{}, err
	}

	kinds, err := linkKinds(links)
	if err != nil {
		return hostRoutes{}, err
	}

	return tableRoutesOf(msgs, kinds)
}

// hostRoutes is the networks this host's routes reach directly, in every table and in the narrow view
// a guest routed by main is refused, and what made every table's view unknown.
type hostRoutes struct {
	all, narrow []netip.Prefix
	allErr      error
}

// errNexthopObject is a route through a nexthop object, whose gateway is in the object.
var errNexthopObject = errors.New("egress: a route goes through a nexthop object, whose gateway this node " +
	"does not read, so which networks this host reaches directly is not known")

const (
	// routesWhat names the route dump in its errors.
	routesWhat = "this host's routes"
	// rtaVia is a gateway of another family (RTA_VIA), and rtaNHID a route through a nexthop
	// object, whose gateway is in the object, not the route (RTA_NH_ID).
	rtaVia  = 18
	rtaNHID = 30
)

// routesOf reads an RTM_GETROUTE dump's messages: every unicast IPv4 route with a destination and
// no gateway, in any table, as the network it reaches. A default route is none of the host's
// networks, through a gateway or a tunnel's link alike. A message that does not read is
// could-not-tell, never a route left out; so is a route through a nexthop object, whose gateway
// this does not read.
func routesOf(msgs []nlMessage) ([]netip.Prefix, error) {
	r, err := tableRoutesOf(msgs, nil)
	if err != nil {
		return nil, err
	}

	return r.all, r.allErr
}

// tableRoutesOf is routesOf, each route also kept in the narrow view a guest routed by main is refused
// (#2088) unless it is in a table but main and local and every device it leaves by directly is one kinds
// names as neither Ethernet nor loopback: a tunnel's. A device kinds does not name is refused, never
// taken for a tunnel. A route through a nexthop object, whose gateway and device are in the object, makes
// every table's view unknown, as it did; in the narrow view its network is refused whatever it is, which
// may refuse more than the host reaches directly and never less, so no narrowed guest's refusal is left
// as it was while one is there.
func tableRoutesOf(msgs []nlMessage, kinds map[int32]linkKind) (hostRoutes, error) {
	var out hostRoutes

	for i := range msgs {
		if msgs[i].kind != syscall.RTM_NEWROUTE {
			continue
		}

		p, table, oifs, ok, err := linkRoute(msgs[i].data)

		if errors.Is(err, errNexthopObject) {
			out.allErr = err

			if p.IsValid() {
				out.narrow = append(out.narrow, p)
			}

			continue
		}

		if err != nil {
			return hostRoutes{}, err
		}

		if !ok {
			continue
		}

		out.all = append(out.all, p)

		if table == syscall.RT_TABLE_MAIN || table == syscall.RT_TABLE_LOCAL || !tunnelOnly(oifs, kinds) {
			out.narrow = append(out.narrow, p)
		}
	}

	return out, nil
}

// tunnelOnly says whether every device of oifs is one kinds names, and none is Ethernet or loopback.
func tunnelOnly(oifs []int32, kinds map[int32]linkKind) bool {
	if len(oifs) == 0 {
		return false
	}

	for _, i := range oifs {
		k, ok := kinds[i]
		if !ok || k.arphrd == syscall.ARPHRD_ETHER || k.arphrd == syscall.ARPHRD_LOOPBACK {
			return false
		}
	}

	return true
}

// linkRoute is the network a route reaches directly, when it is a unicast IPv4 route with a
// destination and no gateway, the table it is in (its header's, or its RTA_TABLE where it has one,
// which is the whole of a table number past 255), and the devices it reaches it by: its own, or each
// next hop's without a gateway.
func linkRoute(data []byte) (netip.Prefix, uint32, []int32, bool, error) {
	if len(data) < syscall.SizeofRtMsg {
		return netip.Prefix{}, 0, nil, false, errors.New("egress: a route that is shorter than its header")
	}

	family, dstLen, table, kind := data[0], int(data[1]), uint32(data[4]), data[7]
	if family != syscall.AF_INET || kind != syscall.RTN_UNICAST || dstLen == 0 {
		return netip.Prefix{}, 0, nil, false, nil
	}

	if dstLen > 32 {
		return netip.Prefix{}, 0, nil, false, fmt.Errorf("egress: an IPv4 route of /%d", dstLen)
	}

	attrs, err := nlAttrs(data[syscall.SizeofRtMsg:])
	if err != nil {
		return netip.Prefix{}, 0, nil, false, fmt.Errorf("egress: read a route's attributes: %w", err)
	}

	var (
		dst      netip.Addr
		gateway  bool
		onLinkNH bool
		nexthop  bool
		oifs     []int32
	)

	for _, a := range attrs {
		switch a.kind {
		case syscall.RTA_DST:
			addr, ok := netip.AddrFromSlice(a.value)
			if !ok || !addr.Is4() {
				return netip.Prefix{}, 0, nil, false, errors.New("egress: a route's destination is not an IPv4 address")
			}

			dst = addr
		case syscall.RTA_GATEWAY:
			if len(a.value) != 4 {
				return netip.Prefix{}, 0, nil, false, errors.New("egress: a route's gateway is not an IPv4 address")
			}

			gateway = true
		case rtaVia:
			if !validVia(a.value) {
				return netip.Prefix{}, 0, nil, false, errors.New("egress: a route's via does not read")
			}

			gateway = true
		case syscall.RTA_OIF:
			if len(a.value) != 4 {
				return netip.Prefix{}, 0, nil, false, errors.New("egress: a route's device is not a number")
			}

			oifs = append(oifs, int32(binary.NativeEndian.Uint32(a.value)))
		case syscall.RTA_MULTIPATH:
			direct, err := directHops(a.value)
			if err != nil {
				return netip.Prefix{}, 0, nil, false, err
			}

			if len(direct) > 0 {
				onLinkNH = true
				oifs = append(oifs, direct...)
			} else {
				gateway = true
			}
		case syscall.RTA_TABLE:
			if len(a.value) != 4 {
				return netip.Prefix{}, 0, nil, false, errors.New("egress: a route's table is not a number")
			}

			table = binary.NativeEndian.Uint32(a.value)
		case rtaNHID:
			nexthop = true
		}
	}

	// A NEXTHOP OBJECT IS COULD-NOT-TELL, SAID WITH ITS TABLE AND ITS NETWORK: its gateway and device are in
	// the object, which this does not read.
	if nexthop {
		if !dst.IsValid() {
			return netip.Prefix{}, table, nil, false, errNexthopObject
		}

		return netip.PrefixFrom(dst, dstLen).Masked(), table, nil, false, errNexthopObject
	}

	if !dst.IsValid() {
		return netip.Prefix{}, 0, nil, false, errors.New("egress: a route names no destination")
	}

	if gateway && !onLinkNH {
		return netip.Prefix{}, 0, nil, false, nil
	}

	return netip.PrefixFrom(dst, dstLen).Masked(), table, oifs, true, nil
}

// directHops is the device of every next hop of an RTA_MULTIPATH value that has no gateway, so that
// the route reaches its network directly through it. Every hop and every attribute is read to its end
// before it answers: one that does not read is could-not-tell, wherever it is.
func directHops(b []byte) ([]int32, error) {
	const hopHeader = 8 // struct rtnexthop: length, flags, hops, ifindex.

	if len(b) == 0 {
		return nil, errors.New("egress: a multipath route names no next hop")
	}

	var direct []int32

	for len(b) > 0 {
		if len(b) < hopHeader {
			return nil, errors.New("egress: a multipath route's next hop is shorter than its header")
		}

		n := int(binary.NativeEndian.Uint16(b[0:2]))
		if n < hopHeader || n > len(b) {
			return nil, errors.New("egress: a multipath route's next hop does not fit its route")
		}

		hasGateway, err := hopHasGateway(b[hopHeader:n])
		if err != nil {
			return nil, err
		}

		if !hasGateway {
			direct = append(direct, int32(binary.NativeEndian.Uint32(b[4:8])))
		}

		b = b[min(align4(n), len(b)):]
	}

	return direct, nil
}

// hopHasGateway reads one next hop's attributes, every one, for a gateway: an IPv4 address, or a
// via naming a family and an address of its width.
func hopHasGateway(b []byte) (bool, error) {
	gateway := false

	for len(b) > 0 {
		if len(b) < syscall.SizeofRtAttr {
			return false, errors.New("egress: a next hop's attribute is shorter than its header")
		}

		n := int(binary.NativeEndian.Uint16(b[0:2]))
		kind := binary.NativeEndian.Uint16(b[2:4])

		if n < syscall.SizeofRtAttr || n > len(b) {
			return false, errors.New("egress: a next hop's attribute does not fit it")
		}

		value := b[syscall.SizeofRtAttr:n]

		switch kind {
		case syscall.RTA_GATEWAY:
			if len(value) != 4 {
				return false, errors.New("egress: a next hop's gateway is not an IPv4 address")
			}

			gateway = true
		case rtaVia:
			if !validVia(value) {
				return false, errors.New("egress: a next hop's via does not read")
			}

			gateway = true
		}

		b = b[min(align4(n), len(b)):]
	}

	return gateway, nil
}

// validVia reads an RTA_VIA value: a family and an address of that family's width.
func validVia(v []byte) bool {
	if len(v) < 2 {
		return false
	}

	switch binary.NativeEndian.Uint16(v[0:2]) {
	case syscall.AF_INET:
		return len(v) == 2+4
	case syscall.AF_INET6:
		return len(v) == 2+16
	default:
		return false
	}
}

func align4(n int) int { return (n + 3) &^ 3 }
