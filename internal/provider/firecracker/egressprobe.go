package firecracker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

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

// errProbeAnswer is an edge that did not take the probe: it answered something but 204, and
// errProbeRefused one that answered 404, a probe it records nothing for (recorded already, too
// old, or never made).
var (
	errProbeAnswer  = errors.New("the edge did not record the probe")
	errProbeRefused = fmt.Errorf("%w: it records nothing for it", errProbeAnswer)
)

// probeEgress measures spec's session's egress from ns, when its start asks it.
func (p *Provider) probeEgress(ctx context.Context, spec provider.Spec, ns netNamespace) {
	if spec.Browser == nil || spec.Browser.EgressProbe == nil {
		return
	}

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

	err := sendEgressProbe(ctx, probe, resolve, ns.Dial, p.probeRoots, admit)

	took := time.Since(began).Round(time.Millisecond)

	switch {
	case err == nil:
		p.log.Info("a browser session's egress was measured", "session", spec.Browser.SessionID, "took", took)
	case errors.Is(err, errProbeRefused):
		// A START ASKED AGAIN probes again, and finds its session's address recorded; but an edge that
		// saw no public address (a private path to it, a balancer in front) answers so too.
		p.log.Warn("a browser session's egress probe was refused: its address is recorded already, its probe "+
			"is unknown, or the edge saw an address no session leaves from", "session", spec.Browser.SessionID,
			"took", took)
	default:
		p.log.Warn("a browser session starts with its egress address unknown: its probe failed",
			"session", spec.Browser.SessionID, "took", took, "error", err)
	}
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

// sendEgressProbe presents probe at its URL: the name resolved by resolve, outside the session's
// namespace, its IPv4 address held to admit and dialled by dial, inside it, over TLS verified by
// roots (nil, the system's), and answered 204. It follows no redirect.
func sendEgressProbe(ctx context.Context, probe *provider.EgressProbe,
	resolve func(ctx context.Context, network, host string) ([]netip.Addr, error),
	dial func(ctx context.Context, to netip.AddrPort) (net.Conn, error), roots *x509.CertPool,
	admit func(netip.Addr) error,
) error {
	if probe == nil || probe.Probe == nil {
		return errors.New("no probe")
	}

	u, err := url.Parse(probe.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return errors.New("the probe's URL is not an https URL to a host")
	}

	port := uint16(443)
	if u.Port() != "" {
		var n uint64

		if _, err := fmt.Sscan(u.Port(), &n); err != nil || n == 0 || n > 65535 {
			return fmt.Errorf("the probe's URL names port %q", u.Port())
		}

		port = uint16(n)
	}

	addr, err := probeAddress(ctx, u.Hostname(), resolve)
	if err != nil {
		return err
	}

	if err := admit(addr); err != nil {
		return err
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx, netip.AddrPortFrom(addr, port))
		},
		TLSClientConfig:   &tls.Config{ServerName: u.Hostname(), RootCAs: roots, MinVersion: tls.VersionTLS12},
		DisableKeepAlives: true,
		ForceAttemptHTTP2: false,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(probe.Probe.Reveal()))
	if err != nil {
		return fmt.Errorf("make the probe's request: %w", err)
	}

	req.Header.Set("Content-Type", "text/plain")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("present the probe: %w", err)
	}
	defer resp.Body.Close()

	// NOTHING OF THE ANSWER IS READ OR QUOTED but its status.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)) //nolint:errcheck // drained for the close alone

	switch resp.StatusCode {
	case http.StatusNoContent:
	case http.StatusNotFound:
		return errProbeRefused
	default:
		return fmt.Errorf("%w: it answered %d", errProbeAnswer, resp.StatusCode)
	}

	return nil
}

// probeAddress is host's IPv4 address, a literal as it is: a session's traffic is IPv4.
func probeAddress(ctx context.Context, host string,
	resolve func(ctx context.Context, network, host string) ([]netip.Addr, error),
) (netip.Addr, error) {
	if a, err := netip.ParseAddr(host); err == nil {
		if !a.Unmap().Is4() {
			return netip.Addr{}, errors.New("the probe's host is not an IPv4 address")
		}

		return a.Unmap(), nil
	}

	addrs, err := resolve(ctx, "ip4", host)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("resolve the probe's host: %w", err)
	}

	for _, a := range addrs {
		if a.Unmap().Is4() {
			return a.Unmap(), nil
		}
	}

	return netip.Addr{}, errors.New("the probe's host has no IPv4 address")
}
