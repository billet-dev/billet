package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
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

// foundRefusal is every IPv4 network a's found job chain refuses (#2129): what an open fork's rules in
// force send to its refusal chain, read from nft's listing of that chain, each destination by the element
// reader the guard's are read by. A chain that cannot be listed, or a destination of a shape billet does
// not read, is could-not-tell.
func (h *Host) foundRefusal(ctx context.Context, a Attachment) ([]netip.Prefix, error) {
	family, name, _ := strings.Cut(a.Kind.table(), " ")

	out, err := h.nft(ctx, "", "-j", "list", "chain", family, name, "job_"+a.Key)
	if err != nil {
		return nil, fmt.Errorf("egress: list the found chain of %s: %w", a.Key, err)
	}

	return refusedBy(out, "refuse_"+a.Key)
}

// refusedBy is every IPv4 destination the rules of a chain's listing that go to target match: each such
// rule's `ip daddr` an address, a prefix, a range or an anonymous set of them, a range as the prefixes
// that cover exactly it. Every other rule, and every other match of one (its DNS's protocols among them),
// is none of it. Measured on nft 1.0.9 (billet-testenv, 2026-12-15): an anonymous set merges touching
// prefixes and lists them as a range, and a single network as a prefix, outside any set.
func refusedBy(listing []byte, target string) ([]netip.Prefix, error) {
	var doc struct {
		Nftables []struct {
			Rule *struct {
				Expr []map[string]json.RawMessage `json:"expr"`
			} `json:"rule"`
		} `json:"nftables"`
	}

	if err := json.Unmarshal(listing, &doc); err != nil {
		return nil, errors.New("egress: a chain's listing is not nft's JSON")
	}

	var out []netip.Prefix

	for _, entry := range doc.Nftables {
		// A CHAIN THIS NODE CLOSED REFUSES EVERYTHING, which no list of networks says: could-not-tell, never
		// a chain that refuses nothing.
		if entry.Rule != nil && dropsAll(entry.Rule.Expr) {
			return nil, errClosedChain
		}

		if entry.Rule == nil || !goesTo(entry.Rule.Expr, target) {
			continue
		}

		for _, expr := range entry.Rule.Expr {
			raw, ok := expr["match"]
			if !ok {
				continue
			}

			var match struct {
				Left struct {
					Payload *struct {
						Protocol string `json:"protocol"`
						Field    string `json:"field"`
					} `json:"payload"`
				} `json:"left"`
				Right json.RawMessage `json:"right"`
			}

			if err := json.Unmarshal(raw, &match); err != nil {
				return nil, errors.New("egress: a match in a chain's listing is not one billet reads")
			}

			if match.Left.Payload == nil || match.Left.Payload.Protocol != "ip" || match.Left.Payload.Field != "daddr" {
				continue
			}

			elements := []json.RawMessage{match.Right}

			var set struct {
				Set []json.RawMessage `json:"set"`
			}

			if json.Unmarshal(match.Right, &set) == nil && set.Set != nil {
				elements = set.Set
			}

			for _, e := range elements {
				iv, err := elementInterval(e)
				if err != nil {
					return nil, err
				}

				out = append(out, prefixesOf(iv)...)
			}
		}
	}

	return out, nil
}

// errClosedChain is a found chain a close of this node's left, a drop of everything.
var errClosedChain = errors.New("egress: the found chain drops everything, as a close leaves it")

// dropsAll says whether a rule drops whatever reaches it: a drop with nothing but a counter before it.
func dropsAll(exprs []map[string]json.RawMessage) bool {
	drop := false

	for _, expr := range exprs {
		for key := range expr {
			switch key {
			case "drop":
				drop = true
			case "counter":
			default:
				return false
			}
		}
	}

	return drop
}

// goesTo says whether a rule's expressions end it at target, by a goto or a jump.
func goesTo(exprs []map[string]json.RawMessage, target string) bool {
	for _, expr := range exprs {
		for _, verb := range []string{"goto", "jump"} {
			raw, ok := expr[verb]
			if !ok {
				continue
			}

			var to struct {
				Target string `json:"target"`
			}

			if json.Unmarshal(raw, &to) == nil && to.Target == target {
				return true
			}
		}
	}

	return false
}

// prefixesOf is the prefixes that cover exactly iv, widest first from its first address.
func prefixesOf(iv interval) []netip.Prefix {
	var out []netip.Prefix

	for first := iv.first; ; {
		bits := 32
		for bits > 0 {
			p := netip.PrefixFrom(first, bits-1).Masked()
			if p.Addr() != first || lastOf(p).Compare(iv.last) > 0 {
				break
			}

			bits--
		}

		p := netip.PrefixFrom(first, bits)
		out = append(out, p)

		next := lastOf(p).Next()
		if !next.IsValid() || lastOf(p).Compare(iv.last) >= 0 {
			return out
		}

		first = next
	}
}
