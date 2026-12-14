package firecracker

import (
	"context"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// routesByMain says whether node.firecracker.workspace_routing asks a namespaced guest to be routed
// by the main table (#2088).
func (p *Provider) routesByMain() bool {
	return p.cfg.WorkspaceRouting == config.WorkspaceRoutingMain && p.egress != nil
}

// errRouteRulesUnread is billet's policy rules that could not be read: could-not-tell, which leaves
// what is in force rather than un-mark every guest.
var errRouteRulesUnread = errors.New("could not read this host's policy rules")

// mayBeRoutedByMain says whether a guest's own rules in force may still be the main table's alone, on a
// node not routing by main now: billet's policy rules are still there, or cannot be read, and some
// guest's own rules were written so, or not by this process (egress's AnyRoutedByMain). Billet's rules
// are taken away only once no guest's may be, so their absence says none is.
func (p *Provider) mayBeRoutedByMain() bool {
	rules, err := p.egress.RouteRules()
	if err == nil && !rules.Main && !rules.Unreachable {
		return false
	}

	return p.egress.AnyRoutedByMain()
}

// changeRouteRule runs `ip rule <verb>` with args, holding the egress exclusion as the host's nft
// writes do, so an ip a killed node had started cannot change the rules after a successor has taken
// the namespace and read them back.
func (p *Provider) changeRouteRule(ctx context.Context, verb string, args []string) error {
	held, err := p.egress.HeldExclusion()
	if err != nil {
		return fmt.Errorf("firecracker: change a policy rule: %w", err)
	}

	if _, err := p.runHolding(ctx, ipBinary, append([]string{"rule", verb}, args...), held); err != nil {
		return fmt.Errorf("firecracker: %s a policy rule for guests routed by main: %w", verb, err)
	}

	return nil
}

// ensureRouteRules puts billet's two policy rules in place where they are missing and proves them
// as the kernel reads them back: both there as billet writes them, nothing but the local table's
// plain lookup ahead, and nothing in the local table through a gateway. Anything else where they would
// decide is refused untouched, since only an operator knows what it is for, and so is a host whose
// rules cannot be read.
func (p *Provider) ensureRouteRules(ctx context.Context) error {
	rules, err := p.egress.RouteRules()
	if err != nil {
		return fmt.Errorf("firecracker: %w: %w", errRouteRulesUnread, err)
	}

	if rules.Blocked != "" {
		return fmt.Errorf("firecracker: %s, so a guest cannot be routed by main alone", rules.Blocked)
	}

	lookup, unreachable := workspacenet.RouteLookupArgs(), workspacenet.RouteUnreachableArgs()

	// THE UNREACHABLE RULE FIRST: alone, it refuses every marked packet, which is closed, never open,
	// while a lookup alone would hand one main cannot route to the next rule.
	for _, add := range []struct {
		there bool
		args  []string
	}{{rules.Unreachable, unreachable}, {rules.Main, lookup}} {
		if add.there {
			continue
		}

		// ONE ANOTHER WRITE ADDED MEANWHILE IS THERE ALL THE SAME: the read below decides.
		if err := p.changeRouteRule(ctx, "add", add.args); err != nil {
			p.log.Warn("could not add a policy rule for guests routed by main; it is read back to decide",
				"error", err)
		}
	}

	rules, err = p.egress.RouteRules()
	if err != nil {
		return fmt.Errorf("firecracker: %w back: %w", errRouteRulesUnread, err)
	}

	if !rules.Proved() {
		return fmt.Errorf("firecracker: this host's policy rules do not read back as billet's (lookup %v, "+
			"unreachable %v, %q)", rules.Main, rules.Unreachable, rules.Blocked)
	}

	return nil
}

// removeRouteRules takes billet's two policy rules away where they read as billet's, for a node whose
// guests are routed by the host once more: called only once the host's rules mark nothing, so no
// packet carries the mark they route. NOTHING WHILE ANOTHER RULE IS IN THE WAY: the kernel deletes the
// first rule a delete matches, and a rule at the same priority naming more than billet's could be it.
func (p *Provider) removeRouteRules(ctx context.Context) error {
	if p.egress == nil {
		return nil
	}

	rules, err := p.egress.RouteRules()
	if err != nil {
		return fmt.Errorf("firecracker: read this host's policy rules: %w", err)
	}

	if !rules.Main && !rules.Unreachable {
		return nil
	}

	if rules.Blocked != "" {
		return fmt.Errorf("firecracker: billet's policy rules are left in place, since %s", rules.Blocked)
	}

	lookup, unreachable := workspacenet.RouteLookupArgs(), workspacenet.RouteUnreachableArgs()

	var errs []error

	// THE LOOKUP FIRST, so a marked packet meanwhile is refused, never handed to the next rule.
	for _, del := range []struct {
		there bool
		args  []string
	}{{rules.Main, lookup}, {rules.Unreachable, unreachable}} {
		if del.there {
			errs = append(errs, p.changeRouteRule(ctx, "del", del.args))
		}
	}

	return errors.Join(errs...)
}
