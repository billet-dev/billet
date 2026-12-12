package browsergateway

import (
	"net/netip"
)

// notPublic are the special-purpose ranges no session reaches, beside what netip says is not
// global unicast or is private: IANA's special-purpose registries' ranges that are not the public
// internet, and IPv6's ways to an IPv4 address (NAT64, 6to4, Teredo), which could name a private
// one.
var notPublic = func() []netip.Prefix {
	ranges := []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"::/8", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20",
		"fec0::/10",
	}

	ps := make([]netip.Prefix, 0, len(ranges))
	for _, s := range ranges {
		ps = append(ps, netip.MustParsePrefix(s))
	}

	return ps
}()

// public is whether a is an address of the public internet: global unicast, not private, and in
// none of the special-purpose ranges. An IPv4 address mapped into IPv6 is judged as itself.
func public(a netip.Addr) bool {
	a = a.Unmap()

	if !a.IsValid() || !a.IsGlobalUnicast() || a.IsPrivate() || a.Zone() != "" {
		return false
	}

	for _, p := range notPublic {
		if p.Contains(a) {
			return false
		}
	}

	return true
}

// Public is whether a is an address of the public internet by the rule a session's destination is
// held to, which a gateway's own resolvers are held to as well.
func Public(a netip.Addr) bool { return public(a) }

// admitted is whether a session may reach a: a public address outside every prefix in deny (the
// deployment's own addresses and what it denies).
func admitted(a netip.Addr, deny []netip.Prefix) bool {
	if !public(a) {
		return false
	}

	a = a.Unmap()

	for _, p := range deny {
		if p.Contains(a) {
			return false
		}
	}

	return true
}
