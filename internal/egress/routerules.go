package egress

import "net/netip"

// RouteRules is what this host's IPv4 policy rules say of a namespaced guest's route by main
// (#2088): whether each of billet's two rules is there exactly as billet writes it (Main, at
// workspacenet.RoutePref, a packet from the workspace range looked up in the main table; Unreachable, at
// workspacenet.UnreachablePref, one main could not route answered unreachable), and Blocked, what
// else is where it would decide first: any rule ahead of them but the kernel's lookup of the local
// table, or another rule at either's priority. Empty when nothing is.
type RouteRules struct {
	Main, Unreachable bool
	Blocked           string
	// Contested says another rule holds one of billet's priorities, which a delete of billet's could
	// take for its own.
	Contested bool
	// Source is the range billet's rules route by main, both naming it; invalid when neither is there.
	Source netip.Prefix
}

// Proved says whether a marked packet is routed by the main table or not at all: both rules there,
// nothing ahead of them.
func (r RouteRules) Proved() bool { return r.Main && r.Unreachable && r.Blocked == "" }

// ReadRouteRules reads this host's policy rules and judges billet's, for `billet check` (#2088).
func ReadRouteRules() (RouteRules, error) { return readRouteRules() }

// MainExit is how the main table's default route leaves this host, for a node whose namespaced
// guests are routed by main alone (#2088): each device it names, and whether every one is an
// Ethernet device, the only kind the host's rules let such a guest's packet out by.
type MainExit struct {
	Devices  []string
	Ethernet bool
}
