//go:build !linux

package egress

import (
	"fmt"
	"net"
	"net/netip"
)

// localAddresses is every IPv4 address this host answers on but loopback's, each with its network.
// Off Linux no guest's rules are written, and the standard library's read is all there is.
func localAddresses() ([]netip.Prefix, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("egress: read this host's addresses: %w", err)
	}

	var out []netip.Prefix

	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}

		addr, ok := netip.AddrFromSlice(n.IP.To4())
		if !ok || addr.IsLoopback() {
			continue
		}

		// AN IPv4-MAPPED IPv6 ADDRESS takes no IPv4, and says nothing of the host's networks.
		ones, bits := n.Mask.Size()
		if bits != 32 {
			continue
		}

		out = append(out, netip.PrefixFrom(addr, ones))
	}

	return out, nil
}
