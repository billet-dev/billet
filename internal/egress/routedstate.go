package egress

import "slices"

// ClosedWhy is why a routed guest this process cannot serve is closed (#1484), from a closed set.
type ClosedWhy string

const (
	// ClosedUnrestored is a guest whose record was read and whose rules, removed by something
	// else, could not be put back.
	ClosedUnrestored ClosedWhy = "rules_unrestored"
	// ClosedUnread is a guest whose record could not be read, or named no policy, so nothing can
	// say what its rules should be.
	ClosedUnread ClosedWhy = "record_unread"
	// ClosedUnproved is a guest this process serves whose rules could not be proved in force, nor
	// written (the host's networks unread, an own address its rules do not refuse), so it closed it.
	ClosedUnproved ClosedWhy = "rules_unproved"
)

// Valid says whether w is one of the closed set.
func (w ClosedWhy) Valid() bool {
	return w == ClosedUnrestored || w == ClosedUnread || w == ClosedUnproved
}

// RoutedState is what this process says of the routed guests it books (#1484), each by its key:
// those closed because it cannot serve them, lost or closed while it serves them, with why, and those
// whose rules it serves. A guest in neither is one it says nothing of.
type RoutedState struct {
	Closed map[string]ClosedWhy
	Served []string
}

// Routed says what this process says of each routed guest it books, and whether it can say anything:
// a host that does not hold its namespace's exclusion, has not read its tables, or has closed says
// nothing, so its caller never takes could-not-tell for served. Under the lifecycle lock, so it waits
// for a sweep or a launch under way.
func (h *Host) Routed() (RoutedState, bool) {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()

	if h.isClosed() || !h.Owns() {
		return RoutedState{}, false
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if !h.scanned {
		return RoutedState{}, false
	}

	state := RoutedState{Closed: map[string]ClosedWhy{}}

	for key, a := range h.live {
		switch {
		case a.Kind != Routed:
		case a.lost:
			state.Closed[key] = a.lostWhy
		case a.closing && a.listed && a.closedByUs:
			// ONCE ITS DROP WENT IN: one nft refused is said nothing of, never said to reach nothing.
			state.Closed[key] = a.closingWhy
		case a.closing:
		case a.applied != "" && !a.closing:
			state.Served = append(state.Served, key)
		}
	}

	slices.Sort(state.Served)

	return state, true
}

// closedWhy is why a loss closes its guest: one whose record was read and named a policy could not have
// its rules put back; any other, nothing could say what they should be.
func (l loss) closedWhy() ClosedWhy {
	if l.file != nil && !l.unknown {
		return ClosedUnrestored
	}

	return ClosedUnread
}

// AnyRoutedByMain says whether any routed guest's own rules in force may refuse it only what the main
// table reaches (#2088): one this process wrote so or may have (mayByMain), one an earlier process left
// that this one has not yet taken up (foundOnStart), or any at all before this host has read its tables.
// A guest whose drop went in is none. The host's rules refuse such a guest any way out but an Ethernet
// device, and billet's policy rules stay, for as long as this says so, whatever the node's routing is
// now. Under the lifecycle lock, so a sweep or a launch under way is counted as written.
func (h *Host) AnyRoutedByMain() bool {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()

	h.mu.Lock()
	defer h.mu.Unlock()

	if !h.scanned {
		return true
	}

	for _, a := range h.live {
		if a.Kind == Routed && a.mayByMain {
			return true
		}
	}

	for _, a := range h.foundOnStart {
		if a.anyRouted() {
			return true
		}
	}

	return false
}

// anyRouted says whether a guest's rules dispatch from a routed interface by its kind or by any element a
// scan found for it, which an earlier process's state can hold beside a bridge port's (#2088).
func (a *attached) anyRouted() bool {
	return a.Kind == Routed || slices.ContainsFunc(a.dispatches, func(t closeTarget) bool { return t.kind == Routed })
}

// AnyRouted says whether any routed guest may run (#2088): one this process serves or books, one an
// earlier process left, or any at all before this host has read its tables. Billet's policy rules for a
// range given before route such a guest's veth, and are not replaced under it.
func (h *Host) AnyRouted() bool {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()

	h.mu.Lock()
	defer h.mu.Unlock()

	if !h.scanned {
		return true
	}

	for _, a := range h.live {
		if a.anyRouted() {
			return true
		}
	}

	for _, a := range h.foundOnStart {
		if a.anyRouted() {
			return true
		}
	}

	return false
}
