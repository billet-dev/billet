package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/billet-dev/billet/internal/workspacenet"
)

// GuestInternalComment names the guard's rule that drops a bridge guest's every packet into
// the internal ranges (the host role's billet_guest_denied_ipv4, its set internal_v4).
const GuestInternalComment = "billet guest -> internal v4"

// CheckGuestsInternal answers whether the host role's guard keeps every guest on bridge off each
// internal range a guest in a namespace of its own is refused (workspacenet.InternalRanges), so
// a runner's fork of an open tier, which the host's rules around namespaces keep off them,
// reaches what its cold runner on that bridge does (#1751): nil, or why not. A guard that cannot
// be read is could-not-tell, never one that keeps them. THE BRIDGE IS ONE OF THE GUARD'S GUEST
// INTERFACES, read from the same listing: a drop matching none of its guests' packets keeps
// them off nothing.
//
// IT READS THE DROP AND ITS SET, not what passes ahead of it: the role writes nothing there
// but drops (a source outside a bridge's subnet, and IPv6, #1404), the limits, the
// established flows and the storage network's mark, which a fork's own rules admit as a
// cold runner's are. What the operator can change is the set, which is read whole.
func (h *Host) CheckGuestsInternal(ctx context.Context, bridge string) error {
	return checkGuestsInternal(ctx, h.nft, bridge)
}

// checkGuestsInternal answers it from one listing of the guard's table, so its set and its
// rules are read as one transaction wrote them.
func checkGuestsInternal(ctx context.Context, run runFunc, bridge string) error {
	doc, g, err := readGuardTable(ctx, run)
	if err != nil {
		return err
	}

	// THE DROP FILTERS ONLY IN A CHAIN THE KERNEL HOOKS, in a table not switched off.
	if !g.hooked["forward"] {
		return fmt.Errorf("egress: the host role's guest firewall has no chain forward of type filter on the "+
			"forward hook, so its drop of a guest's packets to the internal ranges (%q) filters nothing",
			GuestInternalComment)
	}

	if g.flagged {
		return errGuardFlagged
	}

	rules, err := rulesIn(doc, "forward")
	if err != nil {
		return fmt.Errorf("egress: the host role's guest firewall chain forward could not be read: %w", err)
	}

	if !slices.ContainsFunc(rules, guardRule.dropsGuestsInternal) {
		return fmt.Errorf("egress: the host role's guest firewall chain forward holds no whole drop of a bridge "+
			"guest's packets to its internal ranges (%q), so a cold runner may reach what a fork is refused",
			GuestInternalComment)
	}

	guests, err := setNames(doc, "guest_ifaces")
	if err != nil {
		return fmt.Errorf("egress: the host role's guest interfaces could not be read: %w", err)
	}

	if bridge == "" || !slices.Contains(guests, bridge) {
		return fmt.Errorf("egress: the host role's guard does not name %q among its guest interfaces, so its drop "+
			"of a guest's packets to the internal ranges does not hold a cold runner there", bridge)
	}

	held, found, err := setIntervals(doc, "internal_v4")

	switch {
	case err != nil:
		return fmt.Errorf("egress: the host role's internal ranges could not be read: %w", err)
	case !found:
		return errors.New("egress: the host role's guest firewall holds no set internal_v4, so which internal " +
			"ranges a cold runner is refused is not known")
	}

	merged := union(held)

	for _, raw := range workspacenet.InternalRanges() {
		p := netip.MustParsePrefix(raw)

		if !slices.ContainsFunc(merged, func(iv interval) bool { return iv.covers(p) }) {
			return fmt.Errorf("egress: the host role's guard lets a bridge guest reach part of %s, which a runner's "+
				"fork is refused, so an open tier's fork would reach less than its cold runner does; the host's "+
				"billet_guest_denied_ipv4 must cover it", p)
		}
	}

	return nil
}

// dropsGuestsInternal answers whether r is the guard's whole drop of a bridge guest's packets
// to @internal_v4: the guard's guest interfaces, the set, a drop, and nothing that narrows it
// (no mark, no exclusion, no port, no limit).
func (r guardRule) dropsGuestsInternal() bool {
	return r.comment == GuestInternalComment && r.iface == "@guest_ifaces" && r.inInternal && !r.inSet &&
		r.drops && !r.unread && !r.passes && !r.markEq && !r.markNe && !r.ports && len(r.excluded) == 0
}

// setNames is the elements of the guard's set of interface names named name, none where the listing
// holds no such set; an element that is not a name is an error, never one left out.
func setNames(doc nftDocument, name string) ([]string, error) {
	var out []string

	for _, entry := range doc.Nftables {
		raw, ok := entry["set"]
		if !ok {
			continue
		}

		var set struct {
			Name string            `json:"name"`
			Elem []json.RawMessage `json:"elem"`
		}
		if err := json.Unmarshal(raw, &set); err != nil {
			return nil, err
		}

		if set.Name != name {
			continue
		}

		for _, e := range set.Elem {
			var element string
			if err := json.Unmarshal(e, &element); err != nil {
				return nil, errors.New("an element is not an interface's name")
			}

			out = append(out, element)
		}
	}

	return out, nil
}

// setIntervals is the elements of the guard's set named name, and whether the listing holds
// it; an element billet cannot read is an error, never one left out.
func setIntervals(doc nftDocument, name string) ([]interval, bool, error) {
	var (
		out   []interval
		found bool
	)

	for _, entry := range doc.Nftables {
		raw, ok := entry["set"]
		if !ok {
			continue
		}

		var set struct {
			Name string            `json:"name"`
			Elem []json.RawMessage `json:"elem"`
		}
		if err := json.Unmarshal(raw, &set); err != nil {
			return nil, false, err
		}

		if set.Name != name {
			continue
		}

		found = true

		for _, e := range set.Elem {
			iv, err := elementInterval(e)
			if err != nil {
				return nil, false, err
			}

			out = append(out, iv)
		}
	}

	return out, found, nil
}
