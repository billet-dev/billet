package egress

import (
	"errors"
	"fmt"
	"net/netip"
	"syscall"
)

// addressesWhat names the address dump in its errors.
const addressesWhat = "this host's addresses"

// localAddresses is every IPv4 address this host answers on but loopback's, which a guest has one of
// its own of and cannot route to, each with its network: a public guest is kept off the host's own
// networks by them (#1320). Read over rtnetlink by billet's own reader (#1472), with the route dump's
// rules: a dump that cannot be read whole is could-not-tell. An address added with noprefixroute has
// no route beside it, so this is the only read that sees its network.
func localAddresses() ([]netip.Prefix, error) {
	msgs, err := nlDump(syscall.RTM_GETADDR, syscall.AF_INET, addressesWhat)
	if err != nil {
		return nil, err
	}

	return addressesOf(msgs)
}

// addressesOf reads an RTM_GETADDR dump's messages: each IPv4 address as its local address (the peer
// of a point-to-point one is its IFA_ADDRESS, whose network a route says) with its prefix length,
// loopback's left out, as Go's own read gave them. A message that does not read is could-not-tell,
// never an address left out. A point-to-point address added with noprefixroute has no route to its
// peer's network, which is then refused by neither read.
func addressesOf(msgs []nlMessage) ([]netip.Prefix, error) {
	var out []netip.Prefix

	for _, m := range msgs {
		if m.kind != syscall.RTM_NEWADDR {
			continue
		}

		p, ok, err := localAddress(m.data)
		if err != nil {
			return nil, err
		}

		if ok {
			out = append(out, p)
		}
	}

	return out, nil
}

// localAddress is one address message's IPv4 address and its network, when it is an IPv4 one.
func localAddress(data []byte) (netip.Prefix, bool, error) {
	if len(data) < syscall.SizeofIfAddrmsg {
		return netip.Prefix{}, false, errors.New("egress: an address that is shorter than its header")
	}

	family, prefixLen := data[0], int(data[1])
	if family != syscall.AF_INET {
		return netip.Prefix{}, false, nil
	}

	if prefixLen > 32 {
		return netip.Prefix{}, false, fmt.Errorf("egress: an IPv4 address of /%d", prefixLen)
	}

	attrs, err := nlAttrs(data[syscall.SizeofIfAddrmsg:])
	if err != nil {
		return netip.Prefix{}, false, fmt.Errorf("egress: read an address's attributes: %w", err)
	}

	var local, address netip.Addr

	for _, a := range attrs {
		switch a.kind {
		case syscall.IFA_LOCAL, syscall.IFA_ADDRESS:
			addr, ok := netip.AddrFromSlice(a.value)
			if !ok || !addr.Is4() {
				return netip.Prefix{}, false, errors.New("egress: an IPv4 address that is not four bytes")
			}

			if a.kind == syscall.IFA_LOCAL {
				local = addr
			} else {
				address = addr
			}
		}
	}

	if !local.IsValid() {
		local = address
	}

	if !local.IsValid() {
		return netip.Prefix{}, false, errors.New("egress: an IPv4 address message that names no address")
	}

	if local.IsLoopback() {
		return netip.Prefix{}, false, nil
	}

	return netip.PrefixFrom(local, prefixLen), true, nil
}
