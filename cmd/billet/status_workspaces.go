package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// printWorkspaces says what workspaces hold (ADR-017): how many are open in each
// state, and the compute each host is charged for them, which only an explicit
// request ends and which a drain therefore waits on.
//
// IT NEVER FAILS THE COMMAND, for the reason printController does not.
func printWorkspaces(ctx context.Context, env cli.Env, a *alloc.Allocator) {
	open, err := a.OpenWorkspaces(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "workspace unavailable: %v\n", err)

		return
	}

	computes, err := a.OpenWorkspaceComputes(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "workspace unavailable: %v\n", err)

		return
	}

	for _, line := range workspaceStatusLines(open, computes) {
		fmt.Fprintln(env.Stdout, line)
	}
}

// workspaceStatusLines renders what workspaces hold, nothing when they hold
// nothing.
func workspaceStatusLines(open []workspace.Workspace, computes []workspace.Compute) []string {
	if len(open) == 0 && len(computes) == 0 {
		return nil
	}

	byState := map[workspace.State]int{}
	for i := range open {
		byState[open[i].State]++
	}

	states := make([]string, 0, len(byState))
	for s, n := range byState {
		states = append(states, fmt.Sprintf("%d %s", n, s))
	}

	sort.Strings(states)

	summary := "none open"
	if len(states) > 0 {
		summary = strings.Join(states, ", ")
	}

	lines := []string{fmt.Sprintf("workspace %s; only an explicit request suspends or destroys one, and a drain "+
		"waits on what they hold", summary)}

	type held struct {
		count  int
		vcpu   int
		memory config.ByteSize
		build  int
	}

	byNode := map[string]*held{}

	for i := range computes {
		c := &computes[i]

		h := byNode[c.Node]
		if h == nil {
			h = &held{}
			byNode[c.Node] = h
		}

		h.count++
		h.vcpu += c.VCPU
		h.memory += c.Memory

		if c.Kind == workspace.KindGoldenBuild {
			h.build++
		}
	}

	nodes := make([]string, 0, len(byNode))
	for n := range byNode {
		nodes = append(nodes, n)
	}

	sort.Strings(nodes)

	for _, n := range nodes {
		h := byNode[n]

		line := fmt.Sprintf("          %-24s %d compute(s) charged, %d vCPU, %s", n, h.count, h.vcpu, h.memory)
		if h.build > 0 {
			line += fmt.Sprintf(" (%d golden build(s))", h.build)
		}

		lines = append(lines, line)
	}

	return lines
}

// printOwnAddresses says whether each host that runs workspaces or browser sessions or builds
// goldens refuses its own public address (#1437, #1511), as its newest registration said: never
// the address, which no node sends. Under require_own_address it names every host that is placed
// none of them, and why; with nothing required it names each host still learning one, which is
// placed no workspace and no session.
//
// IT NEVER FAILS THE COMMAND, for the reason printController does not.
func printOwnAddresses(ctx context.Context, env cli.Env, a *alloc.Allocator, cfg *config.Config) {
	hosts, err := a.WorkspaceHostOwnAddresses(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "own addr  unavailable: %v\n", err)

		return
	}

	required := cfg != nil && cfg.Server != nil && cfg.Server.Workspaces != nil &&
		cfg.Server.Workspaces.Network != nil && cfg.Server.Workspaces.Network.RequireOwnAddress

	for _, line := range ownAddressLines(hosts, required) {
		fmt.Fprintln(env.Stdout, line)
	}
}

// ownAddressLines renders what each host of workspaces, browser sessions or golden builds said
// of its own address: nothing when no host refuses one, none is required and none is still
// learning one; and with nothing required, of the hosts that do not refuse it, only those still
// learning, which alone are placed less for it.
func ownAddressLines(hosts map[string]string, required bool) []string {
	refusing, learning := 0, false

	names := make([]string, 0, len(hosts))
	for n, said := range hosts {
		names = append(names, n)

		switch said {
		case alloc.OwnAddressYes:
			refusing++
		case alloc.OwnAddressCouldNotTell:
			learning = true
		}
	}

	// A HOST STILL LEARNING ONE IS ALWAYS NAMED: it is placed no workspace and no session, whatever
	// is required (#1511).
	if refusing == 0 && !required && !learning {
		return nil
	}

	sort.Strings(names)

	head := fmt.Sprintf("own addr  %d of %d host(s) of workspaces, browser sessions or golden builds refuse their "+
		"own public address", refusing, len(hosts))
	if required {
		head += "; require_own_address places none of them on any other"
	}

	lines := []string{head}

	for _, n := range names {
		var why string

		switch hosts[n] {
		case alloc.OwnAddressYes:
			continue
		case alloc.OwnAddressCouldNotTell:
		default:
			if !required {
				continue
			}
		}

		switch hosts[n] {
		case alloc.OwnAddressNo:
			why = "learns none (no node.egress.own_address)"
		case alloc.OwnAddressCouldNotTell:
			why = "learns one and cannot vouch for refusing it now (none learned yet, its probe silent for more " +
				"than an hour, or its record unreadable: `billet check` on the node says which); placed no " +
				"workspace or browser session until it can"
		default:
			why = "too old to say"
		}

		lines = append(lines, fmt.Sprintf("          %-24s %s", n, why))
	}

	return lines
}

// printUnplaceableGoldens names every published golden no host's fingerprint matches (#1781), so
// none of its workspaces can be placed: a golden no host has said a fingerprint for, which a
// golden of an alias image was before the hosts could say one, or one built under a host build
// none of them has now.
//
// IT NEVER FAILS THE COMMAND, for the reason printController does not.
func printUnplaceableGoldens(ctx context.Context, env cli.Env, a *alloc.Allocator) {
	goldens, err := a.UnplaceableGoldens(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "goldens   unavailable: %v\n", err)

		return
	}

	for _, line := range unplaceableGoldenLines(goldens) {
		fmt.Fprintln(env.Stdout, line)
	}
}

// unplaceableGoldenLines renders the goldens no host's fingerprint matches: nothing when none is.
func unplaceableGoldenLines(goldens []alloc.GoldenUnplaceable) []string {
	if len(goldens) == 0 {
		return nil
	}

	lines := []string{fmt.Sprintf("goldens   %d published golden(s) no host's fingerprint matches, so none of "+
		"their workspaces is placed", len(goldens))}

	for i := range goldens {
		g := &goldens[i]

		why := "no host has said its fingerprint for it under its current registration (its image " +
			g.Golden.Image + ")"

		// AN UNPINNED IMAGE'S IS ASKED ONLY OF A HOST THAT CAN READ THE GOLDEN'S RECORD, and of its
		// own host until it is shared: said, so nothing is promised that no host will be asked.
		if !g.Golden.PinnedImage() {
			why += fmt.Sprintf("; only a host at wire %d or later is asked", nodeapi.VersionGoldenFingerprint)
			if !g.Golden.Shared {
				why += ", and until it is shared only its own host, " + g.Golden.Node
			}
		}

		if g.Other > 0 {
			why = fmt.Sprintf("%d host(s) said another fingerprint: it was built under a host build none of "+
				"them has now; %s", g.Other, rebuildWords(g))
		}

		lines = append(lines, fmt.Sprintf("          %-24s %s", g.Golden.ID, why))
	}

	return lines
}

// rebuildWords says what became of the rebuild the control plane asks of a golden no host can restore
// (#1928): the failure its build said, so a golden left unrestorable is never left unexplained.
func rebuildWords(g *alloc.GoldenUnplaceable) string {
	if g.Golden.Kind != workspace.GoldenRepository && g.Golden.Kind != workspace.GoldenBase {
		return "rebuild it"
	}

	r := g.Rebuild
	switch {
	case r == nil:
		return "the control plane rebuilds it when it is what a workspace starts from (its repository's newest, or " +
			"base_image's), every host holding it has said another, no build of its scope builds and its scope's " +
			"last rebuild was asked over 6h ago; a host not asked yet keeps it, and a rebuild refused is said in " +
			"the control plane's log"
	case r.State == workspace.GoldenBuilding || r.State == workspace.GoldenPublishing:
		return fmt.Sprintf("its rebuild %s is %s", r.ID, r.State)
	case r.State == workspace.GoldenFailed:
		detail := r.Detail
		if detail == "" {
			detail = "its build said nothing"
		}

		return fmt.Sprintf("its rebuild %s failed (%s); its scope is asked another 6h after it was", r.ID, detail)
	case r.PublishedAt == "" && r.Detail != "":
		// RETIRED WITHOUT EVER BEING PUBLISHED, saying why (#516: a disk unread under a storage limit).
		return fmt.Sprintf("its rebuild %s is %s, never published (%s); its scope is asked another 6h after it was",
			r.ID, r.State, r.Detail)
	default:
		return fmt.Sprintf("its rebuild %s is %s", r.ID, r.State)
	}
}

// printImagesWaited names every Firecracker host placed none of a tier's work for want of the
// guest image it boots (#1544): a pool host importing its image after it joined, or a host
// whose store has no generation of it verified for its guest contract.
//
// IT NEVER FAILS THE COMMAND, for the reason printController does not.
func printImagesWaited(ctx context.Context, env cli.Env, a *alloc.Allocator) {
	hosts, err := a.NodesWaitingForImages(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "images    unavailable: %v\n", err)

		return
	}

	for _, line := range imagesWaitedLines(hosts) {
		fmt.Fprintln(env.Stdout, line)
	}
}

// imagesWaitedLines renders the hosts waiting for a guest image: nothing when none is.
func imagesWaitedLines(hosts []alloc.ImagesWaited) []string {
	if len(hosts) == 0 {
		return nil
	}

	lines := []string{fmt.Sprintf("images    %d host(s) placed no work for a tier's @verified image they have "+
		"not said they hold", len(hosts))}

	for _, h := range hosts {
		lacking := strings.Join(h.Lacking, ", ")
		why := "holds no generation of " + lacking + " verified for its guest contract with its kernel on the " +
			"host (importing, or none passed)"
		if h.Unsaid {
			why = "has not said which images it holds yet (" + lacking + ")"
		}

		lines = append(lines, fmt.Sprintf("          %-24s %s", h.Node, why))
	}

	return lines
}
