package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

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

// bridgeExitBound is the longest a keep of the guest bridges' way out runs, whatever its caller.
const bridgeExitBound = 30 * time.Second

// deviceName is a device name nft's quoted strings read as written.
var deviceName = regexp.MustCompile(`^[A-Za-z0-9_.@:-]{1,15}$`)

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
// Ethernet but one of through, main's own default devices, written whole in one transaction; with no
// bridge, the table taken away.
func bridgeExitScript(bridges, through []string) string {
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

	// MAIN'S OWN WAY OUT LETS OUT, whatever its device: a host whose default is a tunnel (a full-tunnel
	// VPN, PPPoE, raw-ip LTE) leaves by it itself, and so does a guest routed by main.
	except := ""

	// A NAME NFT WOULD NOT READ AS WRITTEN is left out, which lets out less, never the script refused.
	var quoted []string

	for _, d := range slices.Sorted(slices.Values(through)) {
		if deviceName.MatchString(d) && !slices.Contains(quoted, strconv.Quote(d)) {
			quoted = append(quoted, strconv.Quote(d))
		}
	}

	if len(quoted) > 0 {
		except = fmt.Sprintf(" oifname != { %s }", strings.Join(quoted, ", "))
	}

	for _, bridge := range bridges {
		fmt.Fprintf(&s, "add rule %s %s %s iifname %s meta oiftype != ether%s counter drop\n", family, name,
			bridgeExitChain, strconv.Quote(bridge), except)
	}

	return s.String()
}

// bridgeNetworks is the network each of bridges carries, read from its address, beside why each one that
// could not be read was not: could-not-tell for it alone.
func (p *Provider) bridgeNetworks(bridges []string) (map[string]netip.Prefix, error) {
	out := make(map[string]netip.Prefix, len(bridges))

	var errs []error

	for _, bridge := range bridges {
		addr, err := p.bridgeAddress(bridge)
		if err != nil {
			errs = append(errs, fmt.Errorf("firecracker: read the network %s carries: %w", bridge, err))

			continue
		}

		out[bridge] = addr.Masked()
	}

	return out, errors.Join(errs...)
}

// exitNote is what of main's way out a bridge guest routed by main is not given, said beside a keep that
// went well: no default, one covering part of the space, one that refuses, or a network main reaches by a
// tunnel, which the drop keeps such a guest from. "" for nothing.
func exitNote(exit egress.MainExit) string {
	switch {
	case len(exit.Devices) == 0:
		return "the main table has no default route, so guests on the bridges reach only this host's networks"
	case !exit.Covered:
		return "the main table's default routes cover only part of the address space, so guests on the bridges " +
			"reach only that part"
	case exit.Refusing:
		return "the main table holds a default route that refuses, so guests on the bridges may be refused " +
			"what it covers"
	case len(exit.Tunnels) > 0:
		return "the main table routes a network by " + strings.Join(exit.Tunnels, ", ") + ", which guests on the " +
			"bridges are kept from, since it is not an Ethernet device"
	}

	return ""
}

// ensureBridgeExit routes what each guest bridge forwards by main or nowhere, and drops any of it that
// would leave by a device that is not Ethernet but main's own default's (GHSA-7m25): so a VPN that routes
// the host's own traffic by a table of its own (WARP in Include mode) never carries a guest's under the
// host's identity.
//
// THE DROP IS THE GUARANTEE, written first from the bridges' names alone and proved from nft's listing.
// Main's own default devices are let out, whatever they are, since a host whose default is a tunnel leaves
// by it itself; where main's way out cannot be read, none is, and the drop is at its strictest. Billet's two
// policy rules per bridge only give such a guest main's way out instead of the VPN's table, added for each
// bridge whose network is read and whose local lookup comes first, even where the drop could not be
// proved; an operator's identical rules serve as well, judged by effect. NOTHING IS TAKEN AWAY but for a
// bridge the configuration no longer routes, and only once the drop is proved. Nothing here refuses a
// launch: what is wrong is said, never acted on.
func (p *Provider) ensureBridgeExit(ctx context.Context) error {
	p.bridgeExitMu.Lock()
	defer p.bridgeExitMu.Unlock()

	return p.writeBridgeExit(ctx)
}

// writeBridgeExit is ensureBridgeExit, under bridgeExitMu.
func (p *Provider) writeBridgeExit(ctx context.Context) error {
	if p.egress == nil {
		return errors.New("firecracker: this provider has no egress host, so guest bridges' way out is not kept")
	}

	// THE BRIDGES PROVED ROUTED BY MAIN, said to egress whatever becomes of this keep: only those whose rules
	// read back routed while their drop is proved in force narrow their listed guests, and a keep that ends
	// before it can say so narrows none.
	var routed []string

	defer func() { p.egress.SetBridgesRoutedByMain(routed) }()

	if err := p.ownedElsewhere(); err != nil {
		return fmt.Errorf("firecracker: the rules around guest bridges are this network namespace's, and this "+
			"node does not hold it: %w", err)
	}

	bridges := p.exitBridges()

	var errs []error

	// MAIN'S OWN DEFAULT DEVICES, let out; none where they cannot be read. A BRIDGE IS SAID ROUTED BY MAIN
	// to egress only where they are all Ethernet: a guest narrowed by it is kept from a tunnel by the drop
	// alone, which lets main's own default devices out.
	var (
		through  []string
		ethernet bool
	)

	switch exit, err := p.egress.MainExit(); {
	case err != nil:
		errs = append(errs, fmt.Errorf("firecracker: read how the main table leaves this host, so guests on the "+
			"bridges leave by no device that is not Ethernet: %w", err))
	default:
		through, ethernet = exit.Devices, exit.Ethernet

		if note := exitNote(exit); note != "" {
			errs = append(errs, fmt.Errorf("%w: %s", errBridgesNotRouted, note))
		}
	}

	// THE DROP FIRST, from the names alone, proved in force before anything is taken away.
	script := bridgeExitScript(bridges, through)

	dropErr := p.applyRules(ctx, filepath.Join(p.cfg.ChrootBase, ".billet-bridge-exit-"), script, nil)
	if dropErr == nil && len(bridges) > 0 {
		dropErr = p.tablesHold(ctx, []string{bridgeExitTable}, script)
	}

	errs = append(errs, dropErr)

	networks, networksErr := p.bridgeNetworks(bridges)
	errs = append(errs, networksErr)

	rules, err := p.egress.BridgeRules(networks)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("firecracker: read this host's policy rules for guest bridges: %w",
			err))...)
	}

	// BILLET'S RULES FOR A BRIDGE THE CONFIGURATION NO LONGER ROUTES come off, once the drop is proved, the
	// unreachable rule first, so no moment answers its guests unreachable for what main would route.
	if dropErr == nil {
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
	}

	// BILLET'S OWN TWO for each bridge whose network was read, not yet routed by main or nowhere, and whose
	// local lookup comes first, the unreachable rule first, so its lookup is never there without it.
	added := false

	for _, bridge := range bridges {
		route, read := rules.Bridges[bridge]
		if !read || route.Routed || route.NoLocal {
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
			return errors.Join(append(errs, fmt.Errorf("firecracker: read back this host's policy rules for guest "+
				"bridges: %w", err))...)
		}
	}

	for _, bridge := range bridges {
		route, read := rules.Bridges[bridge]
		if read && route.Routed && dropErr == nil && ethernet {
			routed = append(routed, bridge)
		}

		if !read || route.Routed {
			continue
		}

		why := route.Blocked
		if why == "" {
			why = "billet's rules for it do not read back"
		}

		errs = append(errs, fmt.Errorf("%w: %s: %s; its guests still never leave by a device that is not "+
			"Ethernet but main's own", errBridgesNotRouted, bridge, why))
	}

	return errors.Join(errs...)
}

// keepBridgeExit is ensureBridgeExit, what became of it said once until it changes, the write and the
// saying together under bridgeExitMu so no older answer is said after a newer: a sweep, a launch, a
// change of the host's networks and the node's start each ask it, and none is refused by it.
func (p *Provider) keepBridgeExit(ctx context.Context) {
	p.bridgeExitMu.Lock()
	defer p.bridgeExitMu.Unlock()

	// PAST ITS CALLER'S CANCELLATION, bounded: a launch or a sweep that ends must not cut the write between
	// billet's two rules, which would leave the unreachable rule alone until the next keep.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bridgeExitBound)
	defer cancel()

	err := p.writeBridgeExit(ctx)

	said := ""
	if err != nil {
		said = err.Error()
	}

	if p.bridgeExitSaidOnce && said == p.bridgeExitSaid {
		return
	}

	p.bridgeExitSaid, p.bridgeExitSaidOnce = said, true

	if err != nil {
		p.log.Warn("guest bridges' way out is not all billet keeps it; launches go on, and this is tried again "+
			"at the next launch and sweep", "error", err)

		return
	}

	p.log.Info("guest bridges are routed by main or nowhere, and never leave by a device that is not Ethernet "+
		"but main's own", "bridges", p.exitBridges())
}

// KeepBridgeExit is keepBridgeExit, for the node's start, before any guest is launched.
func (p *Provider) KeepBridgeExit(ctx context.Context) { p.keepBridgeExit(ctx) }

// BridgeExitReport is what billet check says of the guest bridges' way out (GHSA-7m25).
type BridgeExitReport struct {
	// Bridges is the bridges routed by main or nowhere, as the configuration asks.
	Bridges []string
	// Through is main's own default devices, which the drop lets out; Ethernet says each is Ethernet.
	// Note is what of main's way out a guest is not given (exitNote), "" for nothing.
	Through  []string
	Ethernet bool
	Note     string
	// Routed is each bridge's rules, judged by effect, for each whose network was read; NetworksErr is
	// why any other's could not be.
	Routed      map[string]egress.BridgeRoute
	NetworksErr error
	// Dropped says the drop is in force for every bridge, as billet writes it; DropErr is why that could
	// not be told, which is never taken for not. A table nft does not hold is no drop.
	Dropped bool
	DropErr error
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

	report.Through, report.Ethernet, report.Note = exit.Devices, exit.Ethernet, exitNote(exit)

	if len(report.Bridges) == 0 {
		return report, nil
	}

	// THE TABLE ASKED FOR BY NAME AMONG THE HOST'S, so one not there is no drop, and anything else that
	// does not list is could-not-tell.
	switch held, err := p.holdsTable(ctx, bridgeExitTable); {
	case err != nil:
		report.DropErr = err
	case !held:
	default:
		report.DropErr = p.tablesHold(ctx, []string{bridgeExitTable}, bridgeExitScript(report.Bridges, exit.Devices))
		report.Dropped = report.DropErr == nil
	}

	// EACH BRIDGE READ ON ITS OWN, one whose network cannot be read said beside the rest.
	networks, networksErr := p.bridgeNetworks(report.Bridges)
	report.NetworksErr = networksErr

	rules, err := readRules(networks)
	if err != nil {
		return report, fmt.Errorf("firecracker: read this host's policy rules for guest bridges: %w", err)
	}

	report.Routed = rules.Bridges

	return report, nil
}

// listedTable is one entry of `nft -j list tables`, a table or anything else nft lists beside it.
type listedTable struct {
	Table *struct {
		Family string `json:"family"`
		Name   string `json:"name"`
	} `json:"table"`
}

// holdsTable says whether nft lists table ("family name") among this host's tables.
func (p *Provider) holdsTable(ctx context.Context, table string) (bool, error) {
	family, name, _ := strings.Cut(table, " ")

	out, err := p.run(ctx, nftBinary, []string{"-j", "list", "tables"})
	if err != nil {
		return false, fmt.Errorf("firecracker: list the host's tables: %w", err)
	}

	var listed struct {
		Nftables []listedTable `json:"nftables"`
	}

	if err := json.Unmarshal(out, &listed); err != nil {
		return false, fmt.Errorf("firecracker: read nft's listing of the host's tables: %w", err)
	}

	return slices.ContainsFunc(listed.Nftables, func(e listedTable) bool {
		return e.Table != nil && e.Table.Family == family && e.Table.Name == name
	}), nil
}
