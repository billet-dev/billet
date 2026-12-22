package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
)

// GuestSourceComment names the guard's drops of a bridge guest's packet from a source outside its
// bridge's subnet, in input and in forward (#1404).
const GuestSourceComment = "billet guest forged source"

// CheckGuestSources answers whether the host role's guard keeps bridge's guests to subnet (#1404):
// a drop, in input and in forward, of every packet arriving on bridge whose source is outside
// subnet (and, in input, not 0.0.0.0, which a DHCP client sends from), ahead of every rule of its
// chain that could let a packet on. Without it, Ubuntu's loose rp_filter forwards a source the
// guest chose off the host un-NATed, and admits one to the host, whose answer is masqueraded to
// it. nil, or why not; a guard that cannot be read is could-not-tell, never one that keeps them.
//
// THE RULES ARE READ, NOT THEIR COMMENTS: a rule is the drop only matching the bridge by its own
// name and the source alone, every source it keeps inside subnet.
func CheckGuestSources(ctx context.Context, bridge string, subnet netip.Prefix) error {
	return checkGuestSources(ctx, runNft, bridge, subnet)
}

// ErrGuestSourcesUnknown is a guard CheckGuestSources could not read (no table, a listing nft
// refused, one it could not parse, or a table switched off): could-not-tell, never a guard that
// keeps them, and never one that does not.
var ErrGuestSourcesUnknown = errors.New("whether the host role's guest firewall keeps a bridge's guests to " +
	"their own addresses could not be told")

func checkGuestSources(ctx context.Context, run runFunc, bridge string, subnet netip.Prefix) error {
	doc, g, err := readGuardTable(ctx, run)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrGuestSourcesUnknown, err)
	}

	if g.flagged {
		return fmt.Errorf("%w: %w", ErrGuestSourcesUnknown, errGuardFlagged)
	}

	for _, chain := range []string{"input", "forward"} {
		if !g.hooked[chain] {
			return fmt.Errorf("egress: the host role's guest firewall has no chain %[1]s of type filter on the "+
				"%[1]s hook, so it does not keep %[2]s's guests to their own addresses", chain, bridge)
		}

		rules, err := rulesIn(doc, chain)
		if err != nil {
			return fmt.Errorf("%w: chain %s: %w", ErrGuestSourcesUnknown, chain, err)
		}

		drops, err := sourceDropsIn(doc, chain, bridge, subnet, chain == "input")
		if err != nil {
			return fmt.Errorf("%w: chain %s: %w", ErrGuestSourcesUnknown, chain, err)
		}

		if !droppedFirst(rules, drops) {
			return fmt.Errorf("egress: the host role's guest firewall chain %s does not drop a packet %s's guests "+
				"send from outside %s (%q) ahead of what it lets on", chain, bridge, subnet.Masked(),
				GuestSourceComment)
		}
	}

	return nil
}

// droppedFirst answers whether a rule drops is true of comes before every rule of rules that
// passes; the two lists are one chain's rules, in order.
func droppedFirst(rules []guardRule, drops []bool) bool {
	for i, r := range rules {
		if i < len(drops) && drops[i] {
			return true
		}

		if r.passes {
			return false
		}
	}

	return false
}

// sourceDropsIn answers, for each of chain's rules in order, whether it is the whole drop of a
// packet arriving on bridge from outside subnet: an iifname match of bridge by its name, a match
// of the IPv4 source unequal to sources all inside subnet (or 0.0.0.0, where unspecified), a
// counter at most, and a drop; nothing else.
func sourceDropsIn(doc nftDocument, chain, bridge string, subnet netip.Prefix, unspecified bool) ([]bool, error) {
	var drops []bool

	for _, entry := range doc.Nftables {
		raw, ok := entry["rule"]
		if !ok {
			continue
		}

		var r struct {
			Chain string                       `json:"chain"`
			Expr  []map[string]json.RawMessage `json:"expr"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}

		if r.Chain != chain {
			continue
		}

		drops = append(drops, dropsOutside(r.Expr, bridge, subnet, unspecified))
	}

	return drops, nil
}

// dropsOutside judges one rule's expressions for sourceDropsIn.
func dropsOutside(exprs []map[string]json.RawMessage, bridge string, subnet netip.Prefix, unspecified bool) bool {
	var named, sourced, dropped bool

	for _, e := range exprs {
		if len(e) != 1 {
			return false
		}

		for kind, body := range e {
			switch kind {
			case "counter":
			case "drop":
				dropped = true
			case "match":
				var m guardMatch
				if json.Unmarshal(body, &m) != nil {
					return false
				}

				switch {
				case m.Left.Meta != nil && m.Left.Meta.Key == "iifname" && m.Op == "==" && !named:
					var name string
					if json.Unmarshal(m.Right, &name) != nil || name != bridge {
						return false
					}

					named = true
				case m.Left.Payload != nil && m.Left.Payload.Protocol == "ip" && m.Left.Payload.Field == "saddr" &&
					m.Op == "!=" && !sourced:
					kept, err := intervalsOf(m.Right)
					if err != nil || !keptInside(kept, subnet, unspecified) {
						return false
					}

					sourced = true
				default:
					return false
				}
			default:
				return false
			}
		}
	}

	return named && sourced && dropped
}

// keptInside answers whether every interval a drop keeps is inside subnet, or is the unspecified
// address alone where unspecified: a drop keeping anything wider lets a chosen source through.
func keptInside(kept []interval, subnet netip.Prefix, unspecified bool) bool {
	if len(kept) == 0 {
		return false
	}

	inside := intervalOf(subnet.Masked())

	for _, iv := range kept {
		zero := netip.IPv4Unspecified()
		if unspecified && iv.first == zero && iv.last == zero {
			continue
		}

		if !inside.holds(iv) {
			return false
		}
	}

	return true
}
