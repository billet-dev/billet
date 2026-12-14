package firecracker

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// anyWorkspaceLink says whether this host holds any workspace veth, made or being made, or could not
// tell: a guest whose egress this process has not taken up yet (a handover, a restore under way) is on
// one, and its veth is routed by billet's rules whatever egress knows of it.
func (p *Provider) anyWorkspaceLink() bool {
	devices, err := p.hostAddrs()
	if err != nil {
		return true
	}

	for name := range devices {
		if strings.HasPrefix(name, config.WorkspaceLinkPrefix) || strings.HasPrefix(name, config.WorkspacePendingPrefix) {
			return true
		}
	}

	return false
}

// errRouteRulesUnread is a read of this host's policy rules that failed.
var errRouteRulesUnread = errors.New("firecracker: read this host's policy rules")

// errRouteRulesLeft is what a write of the host's rules answers when node.firecracker.workspace_routing is
// host and billet's policy rules could not all be taken away: the unreachable rule alone answers every
// guest in a namespace of its own unreachable, so none is launched until they are (#2088).
var errRouteRulesLeft = errors.New("firecracker: billet's policy rules for routing guests by main could not " +
	"all be taken away")

// errNotRoutedByMain is what a write of the host's rules answers when node.firecracker.workspace_routing
// is main and billet's policy rules are not in place: the host's rules are written, the guests refused every
// table's networks, and a launch of one in a namespace of its own refused (#2088).
var errNotRoutedByMain = errors.New("firecracker: node.firecracker.workspace_routing is main, and billet's " +
	"policy rules are not in place, so guests in namespaces of their own are refused every table's networks")

// routedMarker names the empty file beside the jails that says this node has routed a guest by main
// (#2088): written before any guest's own rules may be narrowed, removed only once billet's policy rules
// have come off with no guest's rules left that may be main's. Its presence keeps the refusal of every
// tunnel on a node routing by the host again, however billet's rules have gone.
const routedMarker = ".billet-routed-by-main"

// routesByMain says whether node.firecracker.workspace_routing asks a namespaced guest to be routed
// by the main table (#2088).
func (p *Provider) routesByMain() bool {
	return p.cfg.WorkspaceRouting == config.WorkspaceRoutingMain && p.egress != nil && p.pool.IsValid()
}

// hasRoutedByMain says whether this node has routed a guest by main, by its marker; one that cannot be
// read is yes.
func (p *Provider) hasRoutedByMain() bool {
	_, err := os.Lstat(filepath.Join(p.cfg.ChrootBase, routedMarker))

	return !errors.Is(err, os.ErrNotExist)
}

// mayBeRoutedByMain says whether a guest's own rules in force may still be the main table's alone, on a
// node not routing by main now: some guest's may be (egress's AnyRoutedByMain), and this node has routed
// by main, by its marker or by billet's policy rules still there or unread. A node that never has keeps
// its guests' way out as it was, whatever an earlier process left.
func (p *Provider) mayBeRoutedByMain() bool {
	if !p.egress.AnyRoutedByMain() {
		return false
	}

	if p.hasRoutedByMain() {
		return true
	}

	rules, err := p.egress.RouteRules()

	return err != nil || rules.Main || rules.Unreachable
}

// mayHoldRouteRules says whether billet's policy rules or its marker may be on this node: the marker,
// or the rules there or unread.
func (p *Provider) mayHoldRouteRules() bool {
	if p.hasRoutedByMain() {
		return true
	}

	rules, err := p.egress.RouteRules()

	return err != nil || rules.Main || rules.Unreachable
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

// readRouteRules is egress's read of billet's policy rules.
func (p *Provider) readRouteRules() (egress.RouteRules, error) {
	rules, err := p.egress.RouteRules()
	if err != nil {
		return rules, fmt.Errorf("%w: %w", errRouteRulesUnread, err)
	}

	return rules, nil
}

// storageByMain says whether the host's own routing reaches each of the guard's storage networks by the
// main table (or the local one, which decides before billet's rules for every packet), so a guest routed
// by main reaches it the same way (#2088). One reached by another table, a mesh's, is refused: a guest's
// storage traffic, from the workspace range too, would leave by main's default instead.
func (p *Provider) storageByMain(ctx context.Context) error {
	addrs, err := p.egress.StorageAddresses(ctx)
	if err != nil {
		return err
	}

	for _, a := range addrs {
		out, err := p.run(ctx, ipBinary, []string{"-4", "-j", "route", "get", a.String()})
		if err != nil {
			return fmt.Errorf("firecracker: ask this host's route to its storage network at %s: %w", a, err)
		}

		table, err := workspacenet.RouteGetTable(out)
		if err != nil {
			return fmt.Errorf("firecracker: read this host's route to its storage network at %s: %w", a, err)
		}

		if table != "main" && table != "local" {
			return fmt.Errorf("firecracker: this host reaches its storage network at %s by table %s, not main, "+
				"so a guest routed by main would not reach it", a, bounded(table))
		}
	}

	// AND NOTHING INSIDE IT ANOTHER WAY: a mesh's route to one daemon within a network main reaches, or a
	// throw in main that sends the host on to a later table.
	others, err := p.egress.StorageTables(ctx)
	if err != nil {
		return fmt.Errorf("firecracker: read what routes into this host's storage network: %w", err)
	}

	if len(others) > 0 {
		return fmt.Errorf("firecracker: %s routes into this host's storage network otherwise than main does, so a "+
			"guest routed by main would not reach all of it as the host does", others[0])
	}

	return nil
}

// ensureRouteRules puts billet's two policy rules for the workspace range in place where they are
// missing and proves them as the kernel reads them back: both there as billet writes them, for this
// range, nothing ahead of them but the local table's plain lookup, and no unicast route in the local
// table; the storage network reached by main; and main's own way out fit (egress.MainExit.Fit). Anything else where they would decide is refused
// untouched, since only an operator knows what it is for, and so is a host whose rules cannot be read.
// Billet's rules for another range, a range this node was given before, are taken away first.
//
// THE UNREACHABLE RULE FIRST, AND THE LOOKUP ONLY ONCE IT READS BACK: alone, the unreachable rule refuses
// every packet from the range, which is closed, never open, while a lookup alone would hand one main
// cannot route to the next rule.
func (p *Provider) ensureRouteRules(ctx context.Context) error {
	if err := p.storageByMain(ctx); err != nil {
		return err
	}

	// MAIN'S WAY OUT BY ETHERNET ALONE, every address covered and none refused, and no network it reaches
	// by a tunnel: what a guest routed by main is promised.
	exit, err := p.egress.MainExit()
	if err != nil {
		return fmt.Errorf("firecracker: read how the main table leaves this host: %w", err)
	}

	if why := exit.Fit(); why != "" {
		return fmt.Errorf("firecracker: %s", why)
	}

	rules, err := p.readRouteRules()
	if err != nil {
		return err
	}

	if rules.Source.IsValid() && rules.Source != p.pool.Masked() {
		// NOT UNDER A RUNNING GUEST: its veth, in both ranges, is routed by them, and would be by nothing
		// between their delete and the new rules' add.
		if p.egress.AnyRouted() || p.anyWorkspaceLink() {
			return fmt.Errorf("firecracker: billet's policy rules route %s, not %s, and are replaced only once no "+
				"guest in a namespace of its own runs", rules.Source, p.pool.Masked())
		}

		if err := p.deleteRouteRules(ctx, rules.Source); err != nil {
			return err
		}

		if rules, err = p.readRouteRules(); err != nil {
			return err
		}
	}

	if rules.Blocked != "" {
		return fmt.Errorf("firecracker: %s, so a guest cannot be routed by main alone", rules.Blocked)
	}

	if !rules.Unreachable {
		// ONE ANOTHER WRITE ADDED MEANWHILE IS THERE ALL THE SAME: the read below decides.
		if err := p.changeRouteRule(ctx, "add", workspacenet.RouteUnreachableArgs(p.pool)); err != nil {
			p.log.Warn("could not add a policy rule for guests routed by main; it is read back to decide",
				"error", err)
		}

		if rules, err = p.readRouteRules(); err != nil {
			return err
		}

		if !rules.Unreachable || rules.Blocked != "" {
			return fmt.Errorf("firecracker: billet's unreachable rule does not read back (%q)", rules.Blocked)
		}
	}

	if !rules.Main {
		if err := p.changeRouteRule(ctx, "add", workspacenet.RouteLookupArgs(p.pool)); err != nil {
			p.log.Warn("could not add a policy rule for guests routed by main; it is read back to decide",
				"error", err)
		}

		if rules, err = p.readRouteRules(); err != nil {
			return err
		}
	}

	if !rules.Proved() || rules.Source != p.pool.Masked() {
		return fmt.Errorf("firecracker: this host's policy rules do not read back as billet's for %s (lookup "+
			"%v, unreachable %v, %q)", p.pool, rules.Main, rules.Unreachable, rules.Blocked)
	}

	return nil
}

// deleteRouteRules takes billet's two policy rules for source away, the lookup first and the unreachable
// rule only once it reads gone, so a packet from the range meanwhile is refused, never handed on; NEVER
// WHILE ANOTHER RULE HOLDS ONE OF THEIR PRIORITIES, read before each delete, since the kernel deletes the
// first rule a delete matches; and answers only once neither reads as there.
func (p *Provider) deleteRouteRules(ctx context.Context, source netip.Prefix) error {
	for i, step := range []struct {
		there func(egress.RouteRules) bool
		args  []string
	}{
		{func(r egress.RouteRules) bool { return r.Main }, workspacenet.RouteLookupArgs(source)},
		{func(r egress.RouteRules) bool { return r.Unreachable }, workspacenet.RouteUnreachableArgs(source)},
	} {
		rules, err := p.readRouteRules()
		if err != nil {
			return err
		}

		if !step.there(rules) {
			continue
		}

		// THE UNREACHABLE RULE, THE SECOND, ONLY ONCE THE LOOKUP READS GONE.
		if i == 1 && rules.Main {
			return errors.New("firecracker: billet's lookup rule still reads as there after its delete")
		}

		if rules.Contested {
			return fmt.Errorf("firecracker: billet's policy rules are left in place, since %s", rules.Blocked)
		}

		if err := p.changeRouteRule(ctx, "del", step.args); err != nil {
			return err
		}
	}

	rules, err := p.readRouteRules()
	if err != nil {
		return err
	}

	if rules.Main || rules.Unreachable {
		return errors.New("firecracker: billet's policy rules still read as there after their delete")
	}

	return nil
}

// removeRouteRules takes billet's two policy rules away, whatever range they route, then the node's
// marker, for a node whose guests are routed by the host once more: called only once no guest's own
// rules may be main's.
func (p *Provider) removeRouteRules(ctx context.Context) error {
	if p.egress == nil {
		return nil
	}

	rules, err := p.readRouteRules()
	if err != nil {
		return err
	}

	if rules.Source.IsValid() {
		if err := p.deleteRouteRules(ctx, rules.Source); err != nil {
			return err
		}
	}

	return removeDurably(p.cfg.ChrootBase, routedMarker)
}
