//go:build !linux

package egress

import (
	"errors"
	"net/netip"
)

// ReadBridgeRules is could-not-tell off Linux, where no guest bridge is routed.
func ReadBridgeRules(map[string]netip.Prefix) (BridgeRules, error) {
	return BridgeRules{}, errors.New("egress: this platform has no policy rules to read")
}
