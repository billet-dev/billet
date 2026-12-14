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
)

// A SESSION'S EGRESS, MEASURED (#1565). As a browser session's network is made, after its
// namespace routes out through the host and before its list is attached or its guest exists,
// the node dials the edge's probe from inside the namespace and presents the session's probe:
// the edge records the source address it saw, which is where this session's traffic leaves
// from, the namespace's own masquerade and the host's routes and translation all taken as the
// guest's will be. Nothing of the guest's exists to speak, so the address is billet's
// measurement, never a guest's word.
//
// BOUNDED, AND NEVER THE LAUNCH'S ERROR: a probe that fails or is slow is logged and leaves the
// session's address unknown, holding the start no longer than provider.EgressProbeWithin.

// errProbeAnswer is an edge that did not take the probe: it answered something but 204.
var errProbeAnswer = errors.New("the edge did not record the probe")

// probeEgress measures spec's session's egress from ns, when its start asks it.
func (p *Provider) probeEgress(ctx context.Context, spec provider.Spec, ns netNamespace) {
	if spec.Browser == nil || spec.Browser.EgressProbe == nil {
		return
	}

	probe := spec.Browser.EgressProbe

	ctx, cancel := context.WithTimeout(ctx, provider.EgressProbeWithin)
	defer cancel()

	began := time.Now()

	err := sendEgressProbe(ctx, probe, net.DefaultResolver.LookupNetIP, ns.Dial, nil)
	if err != nil {
		p.log.Warn("a browser session starts with its egress address unknown: its probe failed",
			"session", spec.Browser.SessionID, "took", time.Since(began).Round(time.Millisecond), "error", err)

		return
	}

	p.log.Info("a browser session's egress was measured", "session", spec.Browser.SessionID,
		"took", time.Since(began).Round(time.Millisecond))
}

// sendEgressProbe presents probe at its URL: the name resolved by resolve, outside the session's
// namespace, its IPv4 address dialled by dial, inside it, over TLS verified by roots (nil, the
// system's), and answered 204. It follows no redirect.
func sendEgressProbe(ctx context.Context, probe *provider.EgressProbe,
	resolve func(ctx context.Context, network, host string) ([]netip.Addr, error),
	dial func(ctx context.Context, to netip.AddrPort) (net.Conn, error), roots *x509.CertPool,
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

	if resp.StatusCode != http.StatusNoContent {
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
