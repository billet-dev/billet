package firecracker

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// routesByMain says whether node.firecracker.workspace_routing asks a namespaced guest to be routed
// by the main table (#2088).
func (p *Provider) routesByMain() bool {
	return p.cfg.WorkspaceRouting == config.WorkspaceRoutingMain && p.egress != nil
}

// routeRuleArgs are ip's words for billet's two policy rules, after "rule add" or "rule del": a
// packet carrying the route mark looked up in the main table, and one main cannot route answered
// unreachable, so it is never handed to another table.
func routeRuleArgs() (lookup, unreachable []string) {
	mark := fmt.Sprintf("%#x/0xffffffff", workspacenet.RouteMark)

	return []string{"priority", strconv.Itoa(workspacenet.RoutePref), "fwmark", mark, "lookup", "main"},
		[]string{"priority", strconv.Itoa(workspacenet.UnreachablePref), "fwmark", mark, "unreachable"}
}

// ensureRouteRules puts billet's two policy rules in place where they are missing and proves them
// as the kernel reads them back: both there as billet writes them, nothing but the local table's
// lookup ahead. Anything else where they would decide (a rule ahead, another at their priority) is
// refused untouched, since only an operator knows what it is for, and so is a host whose rules cannot
// be read.
func (p *Provider) ensureRouteRules(ctx context.Context) error {
	rules, err := p.egress.RouteRules()
	if err != nil {
		return fmt.Errorf("firecracker: read this host's policy rules: %w", err)
	}

	if rules.Blocked != "" {
		return fmt.Errorf("firecracker: %s, so a guest cannot be routed by main alone", rules.Blocked)
	}

	lookup, unreachable := routeRuleArgs()

	// THE LOOKUP FIRST: an unreachable rule alone refuses every marked packet, which is closed, never
	// open.
	for _, add := range []struct {
		there bool
		args  []string
	}{{rules.Main, lookup}, {rules.Unreachable, unreachable}} {
		if add.there {
			continue
		}

		// ONE ANOTHER WRITE ADDED MEANWHILE IS THERE ALL THE SAME: the read below decides.
		if _, err := p.run(ctx, ipBinary, append([]string{"rule", "add"}, add.args...)); err != nil {
			p.log.Warn("could not add a policy rule for guests routed by main; it is read back to decide",
				"error", err)
		}
	}

	rules, err = p.egress.RouteRules()
	if err != nil {
		return fmt.Errorf("firecracker: read this host's policy rules back: %w", err)
	}

	if !rules.Proved() {
		return fmt.Errorf("firecracker: this host's policy rules do not read back as billet's (lookup %v, "+
			"unreachable %v, %q)", rules.Main, rules.Unreachable, rules.Blocked)
	}

	return nil
}

// removeRouteRules takes billet's two policy rules away where they read as billet's, for a node whose
// guests are routed by the host once more: called only once the host's rules mark nothing, so no
// packet carries the mark they route. One that does not read as billet's is not touched.
func (p *Provider) removeRouteRules(ctx context.Context) error {
	if p.egress == nil {
		return nil
	}

	rules, err := p.egress.RouteRules()
	if err != nil {
		return fmt.Errorf("firecracker: read this host's policy rules: %w", err)
	}

	lookup, unreachable := routeRuleArgs()

	var errs []error

	for _, del := range []struct {
		there bool
		args  []string
	}{{rules.Unreachable, unreachable}, {rules.Main, lookup}} {
		if !del.there {
			continue
		}

		if _, err := p.run(ctx, ipBinary, append([]string{"rule", "del"}, del.args...)); err != nil {
			errs = append(errs, fmt.Errorf("firecracker: remove a policy rule for guests routed by main: %w", err))
		}
	}

	return errors.Join(errs...)
}
