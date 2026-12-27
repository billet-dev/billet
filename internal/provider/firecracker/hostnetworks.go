package firecracker

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"sync/atomic"
	"time"

	"github.com/billet-dev/billet/internal/netwatch"
	"github.com/billet-dev/billet/internal/provider"
)

// hostNetworksSettle is how long a burst of the kernel's notices is let settle before the host's
// networks are read again: a VPN that comes up changes its address and its routes together.
const hostNetworksSettle = time.Second

// hostNetworksRetry is how long a watch that ended on an error waits before it opens again; the
// sweep rewrites the rules meanwhile.
const hostNetworksRetry = time.Minute

// WatchHostNetworks rewrites the host's rules around running workspaces as soon as the host's
// addresses or routes change (#1467), until ctx ends: those rules refuse every workspace the networks
// the host is on (#1320), read when they are written, so a network the host joins between two
// sweeps (a new address, a VPN that comes up, a route an operator adds) would be reachable from a
// running workspace until the next sweep. The sweep stays the backstop.
//
// THE HOST'S RULES ALONE, AS THE SWEEP WRITES THEM (ensureHostRules), under the namespace's exclusion
// as it is (ADR-049), where a workspace runs, and only when the networks read now are not those last
// written, so billet's own route changes, a workspace's veth among them, rewrite nothing. Never behind
// a workspace's lifecycle lock, which a launch holds for its whole length: what else the sweep keeps
// (a workspace's DHCP) waits for it. A NOTICE LOST, the kernel's socket
// overrun, is could-not-tell, answered by the rewrite whatever the networks read. A platform with no
// such notice, and a host that runs no workspaces, watch nothing.
func (p *Provider) WatchHostNetworks(ctx context.Context) {
	if !p.pool.IsValid() || p.egress == nil {
		return
	}

	for ctx.Err() == nil {
		err := p.watchHostNetworks(ctx)

		switch {
		case ctx.Err() != nil, errors.Is(err, netwatch.ErrUnsupported):
			return
		case err != nil:
			p.log.Warn("this host's network changes are not watched just now, so the rules around running "+
				"workspaces are rewritten for them at the next sweep; the watch is opened again", "error", err,
				"retry_in", hostNetworksRetry)
		}

		if !sleepFor(ctx, hostNetworksRetry) {
			return
		}
	}
}

// sleepFor waits d or until ctx ends, answering whether d passed.
func sleepFor(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// watchHostNetworks is one watch, until ctx ends or the kernel's notices cannot be had.
func (p *Provider) watchHostNetworks(ctx context.Context) error {
	kick := make(chan struct{}, 1)

	var lost atomic.Bool

	done := make(chan error, 1)

	go func() {
		done <- p.watchNetworks(ctx, func(l bool) {
			if l {
				lost.Store(true)
			}

			select {
			case kick <- struct{}{}:
			default:
			}
		})
	}()

	for {
		select {
		case err := <-done:
			return err
		case <-kick:
		}

		// A BURST SETTLES, read once.
		if !sleepFor(ctx, hostNetworksSettle) {
			return <-done
		}

		select {
		case <-kick:
		default:
		}

		p.hostNetworksChanged(ctx, lost.Swap(false))
	}
}

// hostNetworksChanged rewrites the host's rules around running workspaces when the networks read
// now are not those last written, or a notice was lost, or they cannot be read.
func (p *Provider) hostNetworksChanged(ctx context.Context, lost bool) {
	// THE GUEST BRIDGES' WAY OUT FIRST, whatever else changed (GHSA-7m25): main's own may have.
	p.keepBridgeExit(ctx)

	now, err := p.egress.OnLink()
	if err == nil && !lost && p.onLinkWritten(now) {
		return
	}

	instances, err := p.List(ctx)

	unproved, err := provider.SplitUnproved(err)
	if err != nil {
		p.log.Warn("this host's networks changed, and its instances could not be listed to put the rules around "+
			"running workspaces back for them; the next sweep does", "error", err)

		return
	}

	// ONE WITH NO JAIL MAY BE A WORKSPACE THAT RUNS (#2574), so the rules are written for it.
	if len(unproved) == 0 && !slices.ContainsFunc(instances, func(inst *provider.Instance) bool {
		if inst == nil || !inst.Running {
			return false
		}

		_, _, _, err := p.workspaceJail(inst.Name)

		return !errors.Is(err, provider.ErrNotWorkspace)
	}) {
		return
	}

	if err := p.ownedElsewhere(); err != nil {
		p.log.Warn("this host's networks changed, and the rules around running workspaces are not rewritten for "+
			"them while this node does not hold its network namespace's egress tables", "error", err)

		return
	}

	switch err := p.ensureHostRules(ctx); {
	case err == nil || ctx.Err() != nil:
	case errors.Is(err, errNotRoutedByMain) || errors.Is(err, errRouteRulesLeft):
		p.log.Warn("this host's networks changed, and the rules around running workspaces are rewritten for them, "+
			"but guests in namespaces of their own are not routed as configured, so none is launched until they "+
			"are; this is tried again at the next notice or sweep", "error", err)
	default:
		p.log.Error("this host's networks changed, and the rules around running workspaces could not be rewritten "+
			"for them; this is tried again at the next notice or sweep", "error", err)
	}
}

// onLinkWritten says whether now are the networks the host's rules around workspaces were last
// written refusing.
func (p *Provider) onLinkWritten(now []netip.Prefix) bool {
	p.hostRulesMu.Lock()
	defer p.hostRulesMu.Unlock()

	return p.onLinkApplied != nil && samePrefixes(now, p.onLinkApplied)
}

// samePrefixes says whether a and b hold the same prefixes, in any order.
func samePrefixes(a, b []netip.Prefix) bool {
	sorted := func(ps []netip.Prefix) []netip.Prefix {
		out := slices.Clone(ps)
		slices.SortFunc(out, func(x, y netip.Prefix) int {
			if c := x.Addr().Compare(y.Addr()); c != 0 {
				return c
			}

			return x.Bits() - y.Bits()
		})

		return slices.Compact(out)
	}

	return slices.Equal(sorted(a), sorted(b))
}
