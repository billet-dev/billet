package egress

import (
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
)

// SetCovers reads nft's JSON listing of one IPv4 interval set (`nft -j list set …`) and says whether its
// elements together cover every one of want, and what they are as prefixes: the host's set of what every
// workspace is refused, read by its content (#2094). An element of a shape billet does not read, or a
// range no prefix is, is could-not-tell, never a set that covers nothing.
func SetCovers(listing []byte, want []netip.Prefix) (bool, []netip.Prefix, error) {
	var doc struct {
		Nftables []struct {
			Set *struct {
				Elem []json.RawMessage `json:"elem"`
			} `json:"set"`
		} `json:"nftables"`
	}

	if err := json.Unmarshal(listing, &doc); err != nil {
		return false, nil, errors.New("egress: a set's listing is not nft's JSON")
	}

	var (
		elems []json.RawMessage
		found bool
	)

	for _, o := range doc.Nftables {
		if o.Set != nil {
			if found {
				return false, nil, errors.New("egress: a set's listing holds more than one set")
			}

			elems, found = o.Set.Elem, true
		}
	}

	if !found {
		return false, nil, errors.New("egress: a set's listing holds no set")
	}

	held := make([]interval, 0, len(elems))
	prefixes := make([]netip.Prefix, 0, len(elems))

	for _, e := range elems {
		iv, err := elementInterval(e)
		if err != nil {
			return false, nil, err
		}

		p, ok := prefixOf(iv)
		if !ok {
			return false, nil, errors.New("egress: a set holds a range no prefix is")
		}

		held, prefixes = append(held, iv), append(prefixes, p)
	}

	merged := mergeIntervals(held)

	for _, w := range want {
		w = w.Masked()
		need := interval{w.Addr(), lastOf(w)}

		if !slices.ContainsFunc(merged, func(iv interval) bool { return iv.holds(need) }) {
			return false, prefixes, nil
		}
	}

	return true, prefixes, nil
}

// prefixOf is the prefix whose first and last addresses are iv's, if there is one.
func prefixOf(iv interval) (netip.Prefix, bool) {
	for bits := 32; bits >= 0; bits-- {
		p := netip.PrefixFrom(iv.first, bits).Masked()
		if p.Addr() == iv.first && lastOf(p) == iv.last {
			return p, true
		}
	}

	return netip.Prefix{}, false
}

// mergeIntervals joins intervals that overlap or touch, so a want two adjacent elements cover between
// them is seen covered.
func mergeIntervals(in []interval) []interval {
	sorted := slices.Clone(in)
	slices.SortFunc(sorted, func(a, b interval) int { return a.first.Compare(b.first) })

	var out []interval

	for _, iv := range sorted {
		if n := len(out); n > 0 {
			last := &out[n-1]

			// OVERLAPPING, or starting right after it: 255.255.255.255 has no next address.
			next := last.last.Next()
			if iv.first.Compare(last.last) <= 0 || (next.IsValid() && iv.first == next) {
				if iv.last.Compare(last.last) > 0 {
					last.last = iv.last
				}

				continue
			}
		}

		out = append(out, iv)
	}

	return out
}
