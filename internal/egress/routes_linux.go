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
	r, err := readTableRoutes()
	if err != nil {
		return nil, err
	}

	return r.all, r.allErr
}

// mainLinkRoutes is linkRoutes in the main and local tables alone, the only ones a guest routed by
// main reaches (#2088).
func mainLinkRoutes() ([]netip.Prefix, error) {
	r, err := readTableRoutes()
	if err != nil {
		return nil, err
	}

	return r.main, r.mainErr
}

// readTableRoutes reads this host's routes once, every table's and main's and local's apart.
func readTableRoutes() (hostRoutes, error) {
	msgs, err := nlDump(syscall.RTM_GETROUTE, syscall.AF_INET, routesWhat)
	if err != nil {
		return hostRoutes{}, err
	}

	return tableRoutesOf(msgs)
}

// hostRoutes is the networks this host's routes reach directly, in every table and in the main and
// local tables alone, and what made either view unknown.
type hostRoutes struct {
	all, main       []netip.Prefix
	allErr, mainErr error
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
	r, err := tableRoutesOf(msgs)
	if err != nil {
		return nil, err
	}

	return r.all, r.allErr
}

// tableRoutesOf is routesOf, each route also kept apart when it is in the main or the local table,
// the only tables a guest routed by main reaches (#2088).
func tableRoutesOf(msgs []nlMessage) (hostRoutes, error) {
	var out hostRoutes

	for i := range msgs {
		if msgs[i].kind != syscall.RTM_NEWROUTE {
			continue
		}

		p, table, ok, err := linkRoute(msgs[i].data)

		// A NEXTHOP OBJECT MAKES UNKNOWN ONLY THE VIEWS THAT HOLD ITS TABLE: every table's, and main's
		// and local's only when it is in one of them (#2088).
		if errors.Is(err, errNexthopObject) {
			out.allErr = err

			if table == syscall.RT_TABLE_MAIN || table == syscall.RT_TABLE_LOCAL {
				out.mainErr = err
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

		if table == syscall.RT_TABLE_MAIN || table == syscall.RT_TABLE_LOCAL {
			out.main = append(out.main, p)
		}
	}

	return out, nil
}

// linkRoute is the network a route reaches directly, when it is a unicast IPv4 route with a
// destination and no gateway, and the table it is in: its header's, or its RTA_TABLE where it has
// one, which is the whole of a table number past 255.
func linkRoute(data []byte) (netip.Prefix, uint32, bool, error) {
	if len(data) < syscall.SizeofRtMsg {
		return netip.Prefix{}, 0, false, errors.New("egress: a route that is shorter than its header")
	}

	family, dstLen, table, kind := data[0], int(data[1]), uint32(data[4]), data[7]
	if family != syscall.AF_INET || kind != syscall.RTN_UNICAST || dstLen == 0 {
		return netip.Prefix{}, 0, false, nil
	}

	if dstLen > 32 {
		return netip.Prefix{}, 0, false, fmt.Errorf("egress: an IPv4 route of /%d", dstLen)
	}

	attrs, err := nlAttrs(data[syscall.SizeofRtMsg:])
	if err != nil {
		return netip.Prefix{}, 0, false, fmt.Errorf("egress: read a route's attributes: %w", err)
	}

	var (
		dst      netip.Addr
		gateway  bool
		onLinkNH bool
		nexthop  bool
	)

	for _, a := range attrs {
		switch a.kind {
		case syscall.RTA_DST:
			addr, ok := netip.AddrFromSlice(a.value)
			if !ok || !addr.Is4() {
				return netip.Prefix{}, 0, false, errors.New("egress: a route's destination is not an IPv4 address")
			}

			dst = addr
		case syscall.RTA_GATEWAY:
			if len(a.value) != 4 {
				return netip.Prefix{}, 0, false, errors.New("egress: a route's gateway is not an IPv4 address")
			}

			gateway = true
		case rtaVia:
			if !validVia(a.value) {
				return netip.Prefix{}, 0, false, errors.New("egress: a route's via does not read")
			}

			gateway = true
		case syscall.RTA_MULTIPATH:
			direct, err := anyHopDirect(a.value)
			if err != nil {
				return netip.Prefix{}, 0, false, err
			}

			if direct {
				onLinkNH = true
			} else {
				gateway = true
			}
		case syscall.RTA_TABLE:
			if len(a.value) != 4 {
				return netip.Prefix{}, 0, false, errors.New("egress: a route's table is not a number")
			}

			table = binary.NativeEndian.Uint32(a.value)
		case rtaNHID:
			nexthop = true
		}
	}

	// A NEXTHOP OBJECT IS COULD-NOT-TELL, SAID ONCE ITS TABLE IS KNOWN: its gateway is in the object, which
	// this does not read, and only the views that hold its table are made unknown by it.
	if nexthop {
		return netip.Prefix{}, table, false, errNexthopObject
	}

	if !dst.IsValid() {
		return netip.Prefix{}, 0, false, errors.New("egress: a route names no destination")
	}

	if gateway && !onLinkNH {
		return netip.Prefix{}, 0, false, nil
	}

	return netip.PrefixFrom(dst, dstLen).Masked(), table, true, nil
}

// anyHopDirect answers whether any next hop of an RTA_MULTIPATH value has no gateway, so that the
// route reaches its network directly through it. Every hop and every attribute is read to its
// end before it answers: one that does not read is could-not-tell, wherever it is.
func anyHopDirect(b []byte) (bool, error) {
	const hopHeader = 8 // struct rtnexthop: length, flags, hops, ifindex.

	if len(b) == 0 {
		return false, errors.New("egress: a multipath route names no next hop")
	}

	direct := false

	for len(b) > 0 {
		if len(b) < hopHeader {
			return false, errors.New("egress: a multipath route's next hop is shorter than its header")
		}

		n := int(binary.NativeEndian.Uint16(b[0:2]))
		if n < hopHeader || n > len(b) {
			return false, errors.New("egress: a multipath route's next hop does not fit its route")
		}

		hasGateway, err := hopHasGateway(b[hopHeader:n])
		if err != nil {
			return false, err
		}

		direct = direct || !hasGateway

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
