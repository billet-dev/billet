package browsergateway

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/microvmegress"
)

// The gateway's bounds: how long a connection may take to name its session, to send a request's
// head, to be idle between requests, and to name its tunnel's server; how long a name's lookup and
// a dial may take; how long one plain request may hold its origin; and how many connections the
// gateway holds at once.
const (
	preambleWait = 10 * time.Second
	headWait     = 30 * time.Second
	idleWait     = 5 * time.Minute
	helloWait    = 10 * time.Second
	lookupWait   = 5 * time.Second
	dialWait     = 10 * time.Second
	exchangeWait = 10 * time.Minute
	maxConns     = 8192
)

// Resolver resolves a name to its addresses: a *net.Resolver asking the public resolvers the
// gateway is configured with, never the host's own stub.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Config is what a gateway runs with.
type Config struct {
	// Registry is the sessions the gateway knows.
	Registry *Registry
	// Resolver resolves every name a session asks for.
	Resolver Resolver
	// Deny is the deployment's own addresses and every prefix it denies, which no session reaches
	// whatever its rule.
	Deny []netip.Prefix
	// Log is where the gateway says what it refused, by the refusal's kind alone: never a name or
	// an address a session asked for.
	Log *slog.Logger
}

// Gateway serves sessions' connections.
type Gateway struct {
	cfg   Config
	slots chan struct{}
	// reachable is whether a session may reach an address (admitted, against cfg.Deny), which a
	// test replaces to reach its own loopback origins.
	reachable func(netip.Addr) bool
	dial      func(ctx context.Context, address string) (net.Conn, error)
}

// New is a gateway over cfg.
func New(cfg Config) (*Gateway, error) {
	if cfg.Registry == nil || cfg.Resolver == nil || cfg.Log == nil {
		return nil, errors.New("browsergateway: a gateway needs its registry, its resolver and its log")
	}

	g := &Gateway{cfg: cfg, slots: make(chan struct{}, maxConns)}
	g.reachable = func(a netip.Addr) bool { return admitted(a, cfg.Deny) }
	g.dial = func(ctx context.Context, address string) (net.Conn, error) {
		return (&net.Dialer{Timeout: dialWait}).DialContext(ctx, "tcp", address)
	}

	return g, nil
}

// Serve serves l, a TLS listener under the gateway's own key, until ctx ends; a connection past
// the gateway's bound is closed at once.
func (g *Gateway) Serve(ctx context.Context, l net.Listener) error {
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()

	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}

			if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
				continue
			}

			return fmt.Errorf("browsergateway: accept: %w", err)
		}

		select {
		case g.slots <- struct{}{}:
		default:
			_ = conn.Close()

			continue
		}

		wg.Add(1)

		go func() {
			defer wg.Done()
			defer func() { <-g.slots }()

			g.handle(ctx, conn)
		}()
	}
}

// refusal is why a request was refused, by its kind alone.
type refusal string

const (
	refusedForm    refusal = "not a request the gateway carries"
	refusedName    refusal = "a name the session's rule does not admit"
	refusedAddress refusal = "no address the session may reach"
	refusedLookup  refusal = "the name could not be resolved"
	refusedDial    refusal = "no admitted address answered"
	refusedHello   refusal = "the tunnel's server name is not the name it was opened for"
)

func (r refusal) Error() string { return string(r) }

// handle is one connection: its session named, then its requests until one ends it.
func (g *Gateway) handle(ctx context.Context, conn net.Conn) {
	defer conn.Close()

	// THE PREAMBLE ALONE, read exactly: nothing past it is consumed before the session is known.
	if err := conn.SetReadDeadline(time.Now().Add(preambleWait)); err != nil {
		return
	}

	cred, err := microvmegress.ReadPreamble(conn)
	if err != nil {
		return
	}

	// AN UNKNOWN SESSION IS ANSWERED NOTHING: no 407 ever asks the browser for a credential.
	rule, release, err := g.cfg.Registry.claim(cred, conn)
	if err != nil {
		return
	}
	defer release()

	br := bufio.NewReader(conn)

	for first := true; ; first = false {
		wait := idleWait
		if first {
			wait = headWait
		}

		if err := conn.SetReadDeadline(time.Now().Add(wait)); err != nil {
			return
		}

		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}

		if req.Method == http.MethodConnect {
			g.connect(ctx, conn, br, req, rule)

			return
		}

		if !g.plain(ctx, conn, req, rule) {
			return
		}
	}
}

// target is a request's host and port, as an authority names them.
type target struct {
	host string
	port uint16
}

// parseAuthority is an authority's host, lower case, and its port (def when it names none and def
// is not zero).
func parseAuthority(authority string, def uint16) (target, error) {
	host, port, err := net.SplitHostPort(authority)
	if err != nil {
		if def == 0 || strings.Contains(authority, ":") {
			return target{}, refusedForm
		}

		host, port = authority, strconv.Itoa(int(def))
	}

	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil || p == 0 || host == "" {
		return target{}, refusedForm
	}

	return target{host: strings.ToLower(host), port: uint16(p)}, nil
}

// judge answers the addresses a session may reach t at, in the order to try them: its name held to
// the rule before anything is resolved, resolved by the gateway, and only the admitted addresses
// kept. An address named literally is held as itself, and a listed session never names one.
func (g *Gateway) judge(ctx context.Context, t target, rule Rule) ([]netip.AddrPort, error) {
	if a, err := netip.ParseAddr(strings.Trim(t.host, "[]")); err == nil {
		if rule.listed() || !g.reachable(a) {
			return nil, refusedAddress
		}

		return []netip.AddrPort{netip.AddrPortFrom(a.Unmap(), t.port)}, nil
	}

	if !hostName(t.host) || !rule.allows(t.host) {
		return nil, refusedName
	}

	lctx, cancel := context.WithTimeout(ctx, lookupWait)
	defer cancel()

	addrs, err := g.cfg.Resolver.LookupNetIP(lctx, "ip", t.host)
	if err != nil {
		return nil, refusedLookup
	}

	var out []netip.AddrPort

	for _, a := range addrs {
		if g.reachable(a) {
			out = append(out, netip.AddrPortFrom(a.Unmap(), t.port))
		}
	}

	if len(out) == 0 {
		return nil, refusedAddress
	}

	return out, nil
}

// reach dials the first of addrs that answers: each the address judged, never a name.
func (g *Gateway) reach(ctx context.Context, addrs []netip.AddrPort) (net.Conn, error) {
	for _, ap := range addrs {
		c, err := g.dial(ctx, ap.String())
		if err == nil {
			return c, nil
		}
	}

	return nil, refusedDial
}

// refuse answers a refusal and logs its kind.
func (g *Gateway) refuse(conn net.Conn, why error) {
	g.cfg.Log.Info("the gateway refused a session's request", "why", why.Error())

	answer(conn, "HTTP/1.1 403 Forbidden\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
}

// answer writes a whole refusal within its bound. A connection that cannot take it is closed by
// the caller either way, so what the write answered decides nothing.
func answer(conn net.Conn, refusal string) {
	if err := conn.SetWriteDeadline(time.Now().Add(headWait)); err != nil {
		return
	}

	_, _ = io.WriteString(conn, refusal) //nolint:errcheck // the connection ends after it whatever it answered
}

// connect carries a CONNECT tunnel: judged and dialled before it is answered; then, for a listed
// session, held to its TLS server name being the name it was opened for; then carried unread both
// ways until either end closes.
func (g *Gateway) connect(ctx context.Context, conn net.Conn, br *bufio.Reader, req *http.Request, rule Rule) {
	t, err := parseAuthority(req.Host, 0)
	if err != nil {
		g.refuse(conn, err)

		return
	}

	addrs, err := g.judge(ctx, t, rule)
	if err != nil {
		g.refuse(conn, err)

		return
	}

	origin, err := g.reach(ctx, addrs)
	if err != nil {
		g.refuse(conn, err)

		return
	}
	defer origin.Close()

	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	// A LISTED SESSION'S TUNNEL CARRIES ONLY THE NAME IT WAS OPENED FOR (#1641): its first bytes
	// are a ClientHello naming exactly that server, or nothing is carried.
	if rule.listed() {
		if err := conn.SetReadDeadline(time.Now().Add(helloWait)); err != nil {
			return
		}

		name, err := serverName(br)
		if err != nil || name != t.host {
			g.cfg.Log.Info("the gateway refused a session's tunnel", "why", refusedHello.Error())

			return
		}
	}

	if err := conn.SetDeadline(time.Time{}); err != nil {
		return
	}

	splice(conn, br, origin)
}

// splice carries a tunnel both ways, what br already holds first, until either end ends; then
// both end.
func splice(conn net.Conn, br *bufio.Reader, origin net.Conn) {
	done := make(chan struct{}, 2)

	// EITHER WAY'S END ENDS BOTH, whatever it was: a tunnel's copy has no error but its end.
	go func() {
		_, _ = io.Copy(origin, br) //nolint:errcheck // its end is the tunnel's
		_ = origin.Close()
		done <- struct{}{}
	}()

	go func() {
		_, _ = io.Copy(conn, origin) //nolint:errcheck // its end is the tunnel's
		_ = conn.Close()
		done <- struct{}{}
	}()

	<-done
	_ = conn.Close()
	_ = origin.Close()
	<-done
}

// hopHeaders are the headers one hop's alone, which the gateway never carries on: the proxy's
// own (the session's credential among them, if a browser ever sent one) and the connection's.
var hopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection", "TE",
	"Trailer", "Transfer-Encoding", "Upgrade",
}

// stripHop removes the hop-by-hop headers, and every header the Connection header names.
func stripHop(h http.Header) {
	for _, v := range h.Values("Connection") {
		for _, name := range strings.Split(v, ",") {
			if name = strings.TrimSpace(name); name != "" {
				h.Del(name)
			}
		}
	}

	for _, name := range hopHeaders {
		h.Del(name)
	}
}

// plain carries one plain request in absolute form to its origin, judged as a CONNECT's name is,
// and its response back, answering whether the connection may carry another. The request goes on
// with its authority as its Host, whatever Host line it carried (RFC 7230's rule for an absolute
// form, which Go's reader applies), and none of its hop's headers.
func (g *Gateway) plain(ctx context.Context, conn net.Conn, req *http.Request, rule Rule) bool {
	if req.URL == nil || req.URL.Scheme != "http" || req.URL.Host == "" || req.URL.User != nil ||
		req.Header.Get("Upgrade") != "" {
		g.refuse(conn, refusedForm)

		return false
	}

	t, err := parseAuthority(req.URL.Host, 80)
	if err != nil {
		g.refuse(conn, err)

		return false
	}

	addrs, err := g.judge(ctx, t, rule)
	if err != nil {
		g.refuse(conn, err)

		return false
	}

	origin, err := g.reach(ctx, addrs)
	if err != nil {
		g.refuse(conn, err)

		return false
	}
	defer origin.Close()

	if err := origin.SetDeadline(time.Now().Add(exchangeWait)); err != nil {
		return false
	}

	keep := !req.Close

	// ITS HOST IS ITS AUTHORITY: Go's reader set req.Host to the absolute URL's host, whatever Host
	// line the request carried (RFC 7230, 5.4), and req.Write sends it.
	stripHop(req.Header)
	req.Close = true // ONE REQUEST AN ORIGIN CONNECTION: each is judged and dialled alone.

	if _, ok := req.Header["User-Agent"]; !ok {
		req.Header["User-Agent"] = nil // nothing of Go's own is added
	}

	if err := req.Write(origin); err != nil {
		return false
	}

	resp, err := http.ReadResponse(bufio.NewReader(origin), req)
	if err != nil {
		g.refuse(conn, refusedDial)

		return false
	}
	defer resp.Body.Close()

	// NEVER A 407 THE BROWSER WOULD ANSWER WITH A CREDENTIAL: an origin's is answered 502.
	if resp.StatusCode == http.StatusProxyAuthRequired {
		answer(conn, "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")

		return false
	}

	stripHop(resp.Header)

	// A BODY READ TO ITS ORIGIN'S END has no length the browser can frame it by, so it ends the
	// connection too (Go's Response.Write says so on a copy, which resp.Close would not show).
	untilEOF := resp.ContentLength < 0 && len(resp.TransferEncoding) == 0 && bodyAllowed(resp)
	// THE ORIGIN'S OWN CLOSE IS ITS HOP'S ALONE (the gateway asked for it): the browser's connection
	// is kept by the browser's own request.
	resp.Close = !keep || untilEOF

	if err := conn.SetWriteDeadline(time.Now().Add(exchangeWait)); err != nil {
		return false
	}

	if err := resp.Write(conn); err != nil {
		return false
	}

	return !resp.Close
}

// bodyAllowed is whether resp may carry a body: none follows a 1xx, a 204 or a 304, or answers a
// HEAD.
func bodyAllowed(resp *http.Response) bool {
	switch {
	case resp.StatusCode < 200, resp.StatusCode == http.StatusNoContent, resp.StatusCode == http.StatusNotModified:
		return false
	case resp.Request != nil && resp.Request.Method == http.MethodHead:
		return false
	}

	return true
}
