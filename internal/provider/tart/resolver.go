package tart

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// guestNetworkFacts is how many addresses, resolvers and answers a failed guest's network is described by.
const guestNetworkFacts = 4

// guestNetwork is what a guest that could not resolve said of its own network. ITS WORD, and none of its
// words: an address is one only once parsed, with no zone, and everything else is a yes or a no.
type guestNetwork struct {
	addresses, resolvers []netip.Addr
	// addressed is that it listed every address it has.
	addressed bool
	// owned is that one of them was more than link-local, whether or not it is among addresses.
	owned bool
	// unsettled is that setting its resolvers did not end.
	unsettled bool
	route     string
	reached   []string
}

// readGuestNetwork reads what the resolver script printed after `failed`, and reports whether it did.
func readGuestNetwork(out string) (guestNetwork, bool) {
	_, said, failed := strings.Cut("\n"+out, "\nfailed\n")
	if !failed {
		return guestNetwork{}, false
	}

	var seen guestNetwork

	for line := range strings.Lines(said) {
		fields := strings.Fields(line)
		if len(fields) == 1 {
			seen.addressed = seen.addressed || fields[0] == "addressed"
			seen.unsettled = seen.unsettled || fields[0] == "unsettled"
		}

		if len(fields) < 2 {
			continue
		}

		switch fields[0] {
		case "address":
			for _, word := range fields[1:] {
				at, ok := guestAddress(word)
				seen.owned = seen.owned || ok && !at.IsLinkLocalUnicast()
			}
			seen.addresses = addGuestAddresses(seen.addresses, fields[1:])
		case "resolver":
			seen.resolvers = addGuestAddresses(seen.resolvers, fields[1:])
		case "route":
			if yesNo(fields[1]) {
				seen.route = fields[1]
			}
		case "reached":
			at, err := netip.ParseAddr(fields[1])
			if err == nil && at.Zone() == "" && len(fields) == 3 && yesNo(fields[2]) &&
				len(seen.reached) < guestNetworkFacts {
				seen.reached = append(seen.reached, at.String()+" "+fields[2])
			}
		}
	}

	return seen, true
}

func yesNo(word string) bool { return word == "yes" || word == "no" }

func addGuestAddresses(to []netip.Addr, words []string) []netip.Addr {
	for _, word := range words {
		if at, ok := guestAddress(word); ok && len(to) < guestNetworkFacts {
			to = append(to, at)
		}
	}

	return to
}

// guestAddress is the address word is, unless it is loopback's or names a zone.
func guestAddress(word string) (netip.Addr, bool) {
	at, err := netip.ParseAddr(word)

	return at, err == nil && at.Zone() == "" && !at.IsLoopback()
}

// unresolved is the failure of a guest that still resolved nothing with these resolvers. WHETHER IT HAD AN
// ADDRESS COMES FIRST, where it could say: without one no resolver can answer, and the host's DHCP is where to look.
func (g guestNetwork) unresolved(resolvers []string) error {
	if !g.owned && g.addressed {
		return errors.New("the isolated guest reported no address of its own, so it could reach no resolver: look " +
			"at the host's DHCP, whose addresses for guests can run out, not at node.tart.untrusted_dns")
	}

	if g.unsettled {
		return fmt.Errorf("the isolated guest did not finish setting its resolvers to %s in time, so what it "+
			"would ask could still change under a job", strings.Join(resolvers, ", "))
	}

	return fmt.Errorf("the isolated guest could not resolve github.com through %s (node.tart.untrusted_dns), "+
		"without which every job in it would fail to clone; it said its address was %s, that it had a default "+
		"route: %s, that it asked %s, and that it reached port 53 over TCP at: %s", strings.Join(resolvers, ", "),
		joinAddresses(g.addresses), orUnknown(g.route), joinAddresses(g.resolvers),
		orUnknown(strings.Join(g.reached, ", ")))
}

func joinAddresses(all []netip.Addr) string {
	words := make([]string, 0, len(all))
	for _, at := range all {
		words = append(words, at.String())
	}

	return orUnknown(strings.Join(words, ", "))
}

func orUnknown(said string) string {
	if said == "" {
		return "unknown"
	}

	return said
}
