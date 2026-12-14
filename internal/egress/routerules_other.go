//go:build !linux

package egress

import "errors"

// readRouteRules is could-not-tell off Linux, where no guest is routed by main.
func readRouteRules() (RouteRules, error) {
	return RouteRules{}, errors.New("egress: this platform has no policy rules")
}
