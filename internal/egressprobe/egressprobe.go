// Package egressprobe presents a browser session's egress probe at its edge (#1565, ADR-061): the
// one request a node, or the gateway a session leaves through, makes so the edge records the
// address a session's traffic leaves from. Where it is dialled from, which address it may reach
// and how names resolve are its caller's; the request is this package's alone. A leaf of the
// standard library.
package egressprobe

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
	"strconv"
	"strings"
	"time"
)

// Within bounds a probe: it never holds a session's start longer.
const Within = 3 * time.Second

// ErrAnswer is an edge that did not take the probe: it answered something but 204; ErrRefused is
// one that answered 404, a probe it records nothing for (recorded already, too old, never made, or
// seen from an address no session leaves from).
var (
	ErrAnswer  = errors.New("egressprobe: the edge did not record the probe")
	ErrRefused = fmt.Errorf("%w: it records nothing for it", ErrAnswer)
)

// Probe is where a session's probe is presented: the edge's probe URL and the session's probe, a
// bearer credential its caller keeps redacted everywhere but here.
type Probe struct {
	URL    string
	Secret string
}

// Present presents p at its URL: the name resolved by resolve, its IPv4 address held to admit and
// dialled by dial, over TLS verified by roots (nil, the system's), and answered 204. It follows no
// redirect, reads nothing of the answer but its status, and is bounded by ctx alone.
func Present(ctx context.Context, p Probe,
	resolve func(ctx context.Context, network, host string) ([]netip.Addr, error),
	admit func(netip.Addr) error,
	dial func(ctx context.Context, to netip.AddrPort) (net.Conn, error), roots *x509.CertPool,
) error {
	if p.Secret == "" {
		return errors.New("egressprobe: no probe")
	}

	u, err := url.Parse(p.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return errors.New("egressprobe: the probe's URL is not an https URL to a host")
	}

	port := uint16(443)
	if u.Port() != "" {
		n, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || n == 0 {
			return fmt.Errorf("egressprobe: the probe's URL names port %q", u.Port())
		}

		port = uint16(n)
	}

	addr, err := address(ctx, u.Hostname(), resolve)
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

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(p.Secret))
	if err != nil {
		return fmt.Errorf("egressprobe: make the probe's request: %w", err)
	}

	req.Header.Set("Content-Type", "text/plain")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("egressprobe: present the probe: %w", err)
	}
	defer resp.Body.Close()

	// NOTHING OF THE ANSWER IS READ OR QUOTED but its status.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)) //nolint:errcheck // drained for the close alone

	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil
	case http.StatusNotFound:
		return ErrRefused
	default:
		return fmt.Errorf("%w: it answered %d", ErrAnswer, resp.StatusCode)
	}
}

// address is host's IPv4 address, a literal as it is: a session's traffic is IPv4.
func address(ctx context.Context, host string,
	resolve func(ctx context.Context, network, host string) ([]netip.Addr, error),
) (netip.Addr, error) {
	if a, err := netip.ParseAddr(host); err == nil {
		if !a.Unmap().Is4() {
			return netip.Addr{}, errors.New("egressprobe: the probe's host is not an IPv4 address")
		}

		return a.Unmap(), nil
	}

	addrs, err := resolve(ctx, "ip4", host)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("egressprobe: resolve the probe's host: %w", err)
	}

	for _, a := range addrs {
		if a.Unmap().Is4() {
			return a.Unmap(), nil
		}
	}

	return netip.Addr{}, errors.New("egressprobe: the probe's host has no IPv4 address")
}
