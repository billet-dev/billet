package app

import (
	"context"
	"errors"
	"net/netip"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/edge"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// edgeEgressProbes records a browser session's measured egress address for the edge's probe
// route (#1565), in the edge's words: a probe that records nothing, or an address no session
// leaves from, is refused; anything else could not tell. PUBLIC IS workspacenet.IsPublic's word, the
// one judge of where a session may go, so an address a proxy, a tunnel or this network holds is
// never a session's.
type edgeEgressProbes struct {
	a *alloc.Allocator
}

var _ edge.EgressProbes = edgeEgressProbes{}

func (e edgeEgressProbes) RecordEgress(ctx context.Context, probe string, seen netip.Addr) error {
	if !workspacenet.IsPublic(seen.Unmap()) {
		return edge.ErrEgressProbeRefused
	}

	err := e.a.RecordSessionEgress(ctx, probe, seen)

	switch {
	case errors.Is(err, alloc.ErrEgressProbeUnknown), errors.Is(err, alloc.ErrEgressAddress):
		return edge.ErrEgressProbeRefused
	case errors.Is(err, alloc.ErrEgressMismatch):
		return edge.ErrEgressProbeMismatch
	}

	return err
}
