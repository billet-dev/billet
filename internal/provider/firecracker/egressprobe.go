package firecracker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/billet-dev/billet/internal/egressprobe"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// A SESSION'S EGRESS, MEASURED (#1565). As a browser session's network is made, after its
// namespace routes out through the host and before its list is attached or its guest exists,
// the node dials the edge's probe from inside the namespace and presents the session's probe:
// the edge records the source address it saw, which is where this session's traffic leaves
// from. The connection's source is the namespace's own address, translated by the host's rules
// and routes as the guest's traffic will be once the namespace's own rules (not yet in force)
// have put it on that address too. Nothing of the guest's exists to speak.
//
// BOUNDED, AND NEVER THE LAUNCH'S ERROR: a probe that fails or is slow is logged and leaves the
// session's address unknown, holding the start no longer than provider.EgressProbeWithin. AN EDGE
// THE HOST KEEPS SESSIONS FROM (an address that is not public, the node's own, or on a network
// the host is on) is never dialled: the host's rules drop it, and the dial would only wait out
// the bound.

// probeEgress measures spec's session's egress from ns, when its start asks it: an error only for a
// strict context's session whose probe was not answered recorded and matching (provider.EgressRefusal).
func (p *Provider) probeEgress(ctx context.Context, spec provider.Spec, ns netNamespace) error {
	if spec.Browser == nil {
		return nil
	}

	if spec.Browser.EgressProbe == nil {
		if spec.Browser.StrictEgress {
			return &provider.EgressRefusal{Reason: provider.EgressUnmeasured}
		}

		return nil
	}

	parent := ctx

	probe := spec.Browser.EgressProbe

	ctx, cancel := context.WithTimeout(ctx, provider.EgressProbeWithin)
	defer cancel()

	resolve, admit := net.DefaultResolver.LookupNetIP, p.probeAdmits
	if p.probeResolve != nil {
		resolve = p.probeResolve
	}

	if p.probeAdmit != nil {
		admit = p.probeAdmit
	}

	began := time.Now()

	var err error
	if probe.Probe == nil {
		err = errors.New("the start's probe holds no probe")
	} else {
		err = egressprobe.Present(ctx, egressprobe.Probe{URL: probe.URL, Secret: probe.Probe}, resolve, admit,
			ns.Dial, p.probeRoots)
	}

	took := time.Since(began).Round(time.Millisecond)

	switch {
	case err == nil:
		p.log.Info("a browser session's egress was measured", "session", spec.Browser.SessionID, "took", took)
	case errors.Is(err, egressprobe.ErrRefused):
		// A START ASKED AGAIN probes again, and finds its session's address recorded; but an edge that
		// saw no public address (a private path to it, a balancer in front) answers so too.
		p.log.Warn("a browser session's egress probe was refused: its address is recorded already, its probe "+
			"is unknown, or the edge saw an address no session leaves from", "session", spec.Browser.SessionID,
			"took", took)
	case errors.Is(err, egressprobe.ErrMismatch):
		p.log.Warn("a strict browser session was seen from an address that is not its context's pin",
			"session", spec.Browser.SessionID, "took", took)
	default:
		// BY ITS KIND (#2113), a closed word: a lasting misconfiguration told from a passing fault.
		p.log.Warn("a browser session starts with its egress address unknown: its probe failed",
			"session", spec.Browser.SessionID, "took", took, "kind", egressprobe.Kind(err), "error", err)
	}

	if !spec.Browser.StrictEgress {
		return nil
	}

	return provider.StrictRefusal(parent, err)
}

// probeAdmits refuses an edge address the host keeps every session from (admitProbeAddress).
func (p *Provider) probeAdmits(addr netip.Addr) error {
	if p.egress == nil {
		return admitProbeAddress(addr, nil)
	}

	return admitProbeAddress(addr, p.egress.OnLink)
}

// admitProbeAddress refuses an edge address the host keeps every session from: one that is not public,
// or one on a network the host is on, the node's own addresses among them (egress.Host.OnLink), which
// could not be read is refused too. onLink nil reads none: a host with no egress runs no session.
func admitProbeAddress(addr netip.Addr, onLink func() ([]netip.Prefix, error)) error {
	if !workspacenet.IsPublic(addr) {
		return errors.New("the edge's address is not a public one, which a session's traffic cannot reach")
	}

	if onLink == nil {
		return nil
	}

	nets, err := onLink()
	if err != nil {
		return fmt.Errorf("could not tell which networks this host is on: %w", err)
	}

	for _, n := range nets {
		if n.Contains(addr) {
			return errors.New("the edge's address is on a network this host is on, or is its own, which every " +
				"session is refused")
		}
	}

	return nil
}
