package app

import (
	"context"
	"errors"
	"net/netip"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/edge"
)

// edgeEgressProbes records a browser session's measured egress address for the edge's probe
// route (#1565), in the edge's words: a probe that records nothing, or an address no session
// leaves from, is refused; anything else could not tell.
type edgeEgressProbes struct {
	a *alloc.Allocator
}

var _ edge.EgressProbes = edgeEgressProbes{}

func (e edgeEgressProbes) RecordEgress(ctx context.Context, probe string, seen netip.Addr) error {
	err := e.a.RecordSessionEgress(ctx, probe, seen)
	if errors.Is(err, alloc.ErrEgressProbeUnknown) || errors.Is(err, alloc.ErrEgressNotPublic) {
		return edge.ErrEgressProbeRefused
	}

	return err
}
