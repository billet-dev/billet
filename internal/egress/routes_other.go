//go:build !linux

package egress

import (
	"errors"
	"net/netip"
)

// linkRoutes is none off Linux, where no guest's rules are written and its interfaces' masks
// say what networks the host is on.
func linkRoutes() ([]netip.Prefix, error) { return nil, nil }

// narrowLinkRoutes is none off Linux, as linkRoutes is.
func narrowLinkRoutes() ([]netip.Prefix, error) { return nil, nil }

// ReadNarrowRoutes is could-not-tell off Linux, where no guest is routed by main.
func ReadNarrowRoutes() ([]netip.Prefix, error) {
	return nil, errors.New("egress: this platform has no route tables to read")
}
