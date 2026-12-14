package egress

import (
	"context"
	"net/netip"
	"strings"
)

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
	// Covered says the default, or both catch-alls, cover every address; Refusing that a default or a
	// catch-all refuses (a blackhole, unreachable or prohibit route); and Tunnels names each device not
	// Ethernet that another route of main leaves by toward a network not wholly internal.
	Covered  bool
	Refusing bool
	Tunnels  []string
}

// Fit says what of e keeps a guest routed by main from a way out by an Ethernet device alone, every
// address covered and none refused: nothing, or why not.
func (e MainExit) Fit() string {
	switch {
	case len(e.Devices) == 0:
		return "the main table has no default route, so a guest routed by main reaches nothing beyond this host's networks"
	case !e.Covered:
		return "the main table's default routes cover only part of the address space"
	case e.Refusing:
		return "the main table holds a default route that refuses (a blackhole, unreachable or prohibit route)"
	case !e.Ethernet:
		return "the main table's default route leaves by " + strings.Join(e.Devices, ", ") + ", not only Ethernet devices"
	case len(e.Tunnels) > 0:
		return "the main table routes public addresses by " + strings.Join(e.Tunnels, ", ") + ", which is not an Ethernet device"
	}

	return ""
}

// MainExit reads how the main table leaves this host (#2088), as ReadMainExit does or a test says.
func (h *Host) MainExit() (MainExit, error) { return h.mainExit() }

// WithMainExit replaces reading how the main table leaves this host, for a test that wants to know.
func WithMainExit(read func() (MainExit, error)) Option {
	return func(h *Host) { h.mainExit = read }
}

// StorageTables is the tables but main and local holding a route more specific than a default into one of
// the guard's storage networks (#2088), as ReadStorageTables reads them or a test says.
func (h *Host) StorageTables(ctx context.Context) ([]uint32, error) {
	if h.storageTables != nil {
		return h.storageTables(ctx)
	}

	return readStorageTables(ctx, h.nft)
}

// WithStorageTables replaces reading which tables route into the storage networks, for a test.
func WithStorageTables(read func(context.Context) ([]uint32, error)) Option {
	return func(h *Host) { h.storageTables = read }
}
