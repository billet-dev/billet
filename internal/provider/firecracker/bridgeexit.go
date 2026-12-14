package firecracker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// bridgeExitTable is the nftables table that drops what a guest bridge forwards out of any device that
// is not Ethernet (GHSA-7m25), and bridgeExitChain its one chain.
const (
	bridgeExitTable = "inet billet_bridge_exit"
	bridgeExitChain = "forward"
)

// errBridgesNotRouted says guest bridges are not routed by main, and why, for a log or billet check.
var errBridgesNotRouted = errors.New("firecracker: guests on the bridges are not routed by main")

// exitBridges is the guest bridges routed by main or nowhere (GHSA-7m25): the untrusted one always, and
// the trusted one unless node.firecracker.bridge_routing is host.
func (p *Provider) exitBridges() []string {
	var out []string

	if p.cfg.Bridge != "" && p.cfg.BridgeRouting != config.BridgeRoutingHost {
		out = append(out, p.cfg.Bridge)
	}

	if p.cfg.UntrustedBridge != "" && p.cfg.UntrustedBridge != p.cfg.Bridge {
		out = append(out, p.cfg.UntrustedBridge)
	}

	return out
}

// bridgeExitScript is the table that drops what each of bridges forwards out of any device that is not
// Ethernet, written whole in one transaction; with none, the table taken away.
func bridgeExitScript(bridges []string) string {
	family, name, _ := strings.Cut(bridgeExitTable, " ")

	var s strings.Builder

	fmt.Fprintf(&s, "add table %s %s\n", family, name)

	if len(bridges) == 0 {
		fmt.Fprintf(&s, "delete table %s %s\n", family, name)

		return s.String()
	}

	fmt.Fprintf(&s, "flush table %s %s\n", family, name)
	// AHEAD OF THE FILTER PRIORITY, so the drop is judged before any table's accept would end the hook
	// in that table; a drop in any base chain at the hook is final whatever another accepts.
	fmt.Fprintf(&s, "add chain %s %s %s { type filter hook forward priority filter - 10; policy accept; }\n",
		family, name, bridgeExitChain)

	for _, bridge := range bridges {
		fmt.Fprintf(&s, "add rule %s %s %s iifname %s meta oiftype != ether counter drop\n", family, name,
			bridgeExitChain, strconv.Quote(bridge))
	}

	return s.String()
}

// bridgeNetworks is the network each of bridges carries, read from its address: could-not-tell for one
// that cannot be read.
func (p *Provider) bridgeNetworks(bridges []string) (map[string]netip.Prefix, error) {
	out := make(map[string]netip.Prefix, len(bridges))

	for _, bridge := range bridges {
		addr, err := p.bridgeAddress(bridge)
		if err != nil {
			return nil, fmt.Errorf("firecracker: read the network %s carries: %w", bridge, err)
		}

		out[bridge] = addr.Masked()
	}

	return out, nil
}

// ensureBridgeExit routes what each guest bridge forwards by main or nowhere, and drops any of it that
// would leave by a device that is not Ethernet (GHSA-7m25), where main's own way out is Ethernet: so a
// VPN that routes the host's own traffic by a table of its own (WARP in Include mode) never carries a
// guest's under the host's identity.
//
// THE DROP IS THE GUARANTEE, written first and proved from nft's listing; billet's two policy rules per
// bridge only give such a guest main's way out instead of none, and an operator's identical rules serve
// as well, judged by effect. ON A HOST WHOSE MAIN LEAVES BY A TUNNEL, the host's only way out, neither is
// written and what billet wrote comes off, so a guest leaves as the host does. A READ THAT FAILS leaves
// what is in force. Nothing here refuses a launch: its error is said, never acted on.
func (p *Provider) ensureBridgeExit(ctx context.Context) error {
	if p.egress == nil {
		return nil
	}

	p.bridgeExitMu.Lock()
	defer p.bridgeExitMu.Unlock()

	if err := p.ownedElsewhere(); err != nil {
		return fmt.Errorf("firecracker: the rules around guest bridges are this network namespace's, and this "+
			"node does not hold it: %w", err)
	}

	exit, err := p.egress.MainExit()
	if err != nil {
		return fmt.Errorf("firecracker: read how the main table leaves this host, to route guest bridges by it: %w",
			err)
	}

	bridges := p.exitBridges()

	var notFit error

	if why := exit.Fit(); why != "" {
		bridges, notFit = nil, fmt.Errorf("%w, since %s; they leave by the host's own routing", errBridgesNotRouted,
			why)
	}

	networks, err := p.bridgeNetworks(bridges)
	if err != nil {
		return err
	}

	// THE DROP FIRST, proved in force before any rule is changed.
	script := bridgeExitScript(bridges)

	if err := p.applyRules(ctx, filepath.Join(p.cfg.ChrootBase, ".billet-bridge-exit-"), script, nil); err != nil {
		return errors.Join(notFit, err)
	}

	if len(bridges) > 0 {
		if err := p.tablesHold(ctx, []string{bridgeExitTable}, script); err != nil {
			return err
		}
	}

	rules, err := p.egress.BridgeRules(networks)
	if err != nil {
		return errors.Join(notFit, fmt.Errorf("firecracker: read this host's policy rules for guest bridges: %w", err))
	}

	var errs []error

	// BILLET'S RULES FOR A BRIDGE NO LONGER ROUTED BY MAIN come off, the unreachable rule first, so no
	// moment answers its guests unreachable for what main would route.
	for _, bridge := range slices.Sorted(maps.Keys(rules.Owned)) {
		if slices.Contains(bridges, bridge) {
			continue
		}

		owned := rules.Owned[bridge]

		if owned.Unreachable {
			errs = append(errs, p.changeRouteRule(ctx, "del", workspacenet.BridgeUnreachableArgs(bridge)))
		}

		if owned.Lookup {
			errs = append(errs, p.changeRouteRule(ctx, "del", workspacenet.BridgeLookupArgs(bridge)))
		}
	}

	// BILLET'S OWN TWO for each bridge not yet routed by main or nowhere, the unreachable rule first, so its
	// lookup is never there without it.
	added := false

	for _, bridge := range bridges {
		route := rules.Bridges[bridge]
		if route.Routed {
			continue
		}

		if !route.Unreachable {
			if err := p.changeRouteRule(ctx, "add", workspacenet.BridgeUnreachableArgs(bridge)); err != nil {
				errs = append(errs, err)

				continue
			}
		}

		if !route.Lookup {
			if err := p.changeRouteRule(ctx, "add", workspacenet.BridgeLookupArgs(bridge)); err != nil {
				errs = append(errs, err)

				continue
			}
		}

		added = true
	}

	if added {
		if rules, err = p.egress.BridgeRules(networks); err != nil {
			return errors.Join(notFit, fmt.Errorf("firecracker: read back this host's policy rules for guest "+
				"bridges: %w", err))
		}
	}

	for _, bridge := range bridges {
		if route := rules.Bridges[bridge]; !route.Routed {
			why := route.Blocked
			if why == "" {
				why = "billet's rules for it do not read back"
			}

			errs = append(errs, fmt.Errorf("%w: %s: %s; its guests still never leave by a device that is not "+
				"Ethernet", errBridgesNotRouted, bridge, why))
		}
	}

	return errors.Join(append([]error{notFit}, errs...)...)
}

// keepBridgeExit is ensureBridgeExit, its error said once until it changes: a sweep, a launch and the
// node's start each ask it, and none is refused by it.
func (p *Provider) keepBridgeExit(ctx context.Context) {
	err := p.ensureBridgeExit(ctx)

	said := ""
	if err != nil {
		said = err.Error()
	}

	p.bridgeExitSaidMu.Lock()
	defer p.bridgeExitSaidMu.Unlock()

	if said == p.bridgeExitSaid {
		return
	}

	p.bridgeExitSaid = said

	if err != nil {
		p.log.Warn("guest bridges' way out is not as billet keeps it; launches go on, and this is tried again "+
			"at the next launch and sweep", "error", err)

		return
	}

	p.log.Info("guest bridges are routed by main or nowhere, and never leave by a device that is not Ethernet",
		"bridges", p.exitBridges())
}

// KeepBridgeExit is keepBridgeExit, for the node's start, before any guest is launched.
func (p *Provider) KeepBridgeExit(ctx context.Context) { p.keepBridgeExit(ctx) }

// BridgeExitReport is what billet check says of the guest bridges' way out (GHSA-7m25).
type BridgeExitReport struct {
	// Bridges is the bridges routed by main or nowhere, as the configuration asks.
	Bridges []string
	// NotFit is why main's own way out is not Ethernet, "" when it is.
	NotFit string
	// Routed is each bridge's rules, judged by effect.
	Routed map[string]egress.BridgeRoute
	// Dropped says the drop of a non-Ethernet exit is in force for every bridge.
	Dropped bool
}

// CheckBridgeExit reads, and writes nothing, what ensureBridgeExit keeps: for billet check.
func (p *Provider) CheckBridgeExit(ctx context.Context) (BridgeExitReport, error) {
	report := BridgeExitReport{Bridges: p.exitBridges()}

	readExit, readRules := egress.ReadMainExit, egress.ReadBridgeRules
	if p.egress != nil {
		readExit, readRules = p.egress.MainExit, p.egress.BridgeRules
	}

	exit, err := readExit()
	if err != nil {
		return report, fmt.Errorf("firecracker: read how the main table leaves this host: %w", err)
	}

	report.NotFit = exit.Fit()

	networks, err := p.bridgeNetworks(report.Bridges)
	if err != nil {
		return report, err
	}

	rules, err := readRules(networks)
	if err != nil {
		return report, fmt.Errorf("firecracker: read this host's policy rules for guest bridges: %w", err)
	}

	report.Routed = rules.Bridges
	report.Dropped = len(report.Bridges) > 0 &&
		p.tablesHold(ctx, []string{bridgeExitTable}, bridgeExitScript(report.Bridges)) == nil

	return report, nil
}
