package firecracker

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"sync/atomic"
	"time"

	"github.com/billet-dev/billet/internal/netwatch"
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
// THE SAME REWRITE THE SWEEP RUNS (KeepWorkspaces), under the namespace's exclusion as it is
// (ADR-049), and only when the networks read now are not those last written, so billet's own route
// changes, a workspace's veth among them, rewrite nothing. A NOTICE LOST, the kernel's socket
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

		select {
		case <-ctx.Done():
			return
		case <-time.After(hostNetworksRetry):
		}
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
		select {
		case <-ctx.Done():
			return <-done
		case <-time.After(hostNetworksSettle):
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
	now, err := p.egress.OnLink()
	if err == nil && !lost && p.onLinkWritten(now) {
		return
	}

	instances, err := p.List(ctx)
	if err != nil {
		p.log.Warn("this host's networks changed, and its instances could not be listed to put the rules around "+
			"running workspaces back for them; the next sweep does", "error", err)

		return
	}

	p.KeepWorkspaces(ctx, instances)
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
