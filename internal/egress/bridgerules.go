package egress

import "net/netip"

// BridgeRoute is what a guest bridge's forwarded packets meet in this host's policy rules
// (GHSA-7m25): whether they are routed by main or nowhere, judged by effect whoever wrote the rules,
// what decides them first otherwise, and which of billet's own two rules for the bridge are there.
type BridgeRoute struct {
	// Routed says the first rule after the local table's lookup that can match a packet the bridge
	// forwards looks it up in main, and the next answers it unreachable, each selecting the bridge as its
	// input device and nothing else.
	Routed bool
	// Blocked is why not, when a rule decides such a packet first; "" for none. NoLocal says the local
	// table's plain lookup at priority 0 is not seen first: billet's rules would then decide a packet to
	// the host's own addresses before it is delivered, and are not added.
	Blocked string
	NoLocal bool
	// Lookup and Unreachable say billet's own rules for the bridge (workspacenet.BridgeLookupArgs and
	// BridgeUnreachableArgs, RouteProtocol) are there.
	Lookup, Unreachable bool
}

// BridgeRules is BridgeRoute for each bridge asked, and billet's own rules for every bridge they name,
// a bridge no longer asked among them.
type BridgeRules struct {
	Bridges map[string]BridgeRoute
	Owned   map[string]BridgeRoute
}

// BridgeRules reads this host's policy rules for the guest bridges asked, each by the network it
// carries (GHSA-7m25), as ReadBridgeRules does or a test says.
func (h *Host) BridgeRules(bridges map[string]netip.Prefix) (BridgeRules, error) {
	if h.bridgeRules != nil {
		return h.bridgeRules(bridges)
	}

	return ReadBridgeRules(bridges)
}

// WithBridgeRules replaces reading the guest bridges' policy rules, for a test.
func WithBridgeRules(read func(map[string]netip.Prefix) (BridgeRules, error)) Option {
	return func(h *Host) { h.bridgeRules = read }
}
