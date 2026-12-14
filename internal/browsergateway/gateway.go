package browsergateway

import (
	"bufio"
	"context"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/billet-dev/billet/internal/egressprobe"
	"github.com/billet-dev/billet/internal/microvmegress"
)

// The gateway's bounds: how long a connection may take to name its session, to send a request's
// head, to be idle between requests, and to name its tunnel's server; how long a name's lookup, one
// dial and every dial of one request together may take; how long one plain request may hold its
// origin; how long a tunnel may carry nothing either way (as the guest's forwarder holds it); the
// most a request's or a response's head may hold; and how many connections the gateway holds at
// once.
const (
	preambleWait = 10 * time.Second
	headWait     = 30 * time.Second
	idleWait     = 5 * time.Minute
	helloWait    = 10 * time.Second
	lookupWait   = 5 * time.Second
	dialWait     = 10 * time.Second
	reachWait    = 20 * time.Second
	exchangeWait = 10 * time.Minute
	tunnelIdle   = 15 * time.Minute
	maxHead      = 64 << 10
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
	// Held is whether this host holds or refuses an address now, asked of every address a session
	// would reach: what it answers is refused, as Deny's is. A deployment's gateway leaves it nil,
	// its unit denying it the host's own addresses (ProveRefusals); `billet dev browsers`' runs in
	// the developer's own process, whose addresses change under it (#1031), and a Firecracker
	// node's asks its guest's refusals as its rules hold them now (#1641).
	Held func(netip.Addr) bool
	// IPv4Only resolves and reaches IPv4 alone: a Firecracker node's sessions have no IPv6, and
	// none of a node's refusals name it (#1641).
	IPv4Only bool
	// ProbeOrigin is the deployment's edge, as an https origin, at which the gateway presents a
	// session's egress probe (#1565, ProbeEgress), and the only one: empty, it presents none.
	ProbeOrigin string
}

// Gateway serves sessions' connections.
type Gateway struct {
	cfg   Config
	slots chan struct{}
	// reachable is whether a session may reach an address (the public internet's, outside
	// cfg.Deny and cfg.Held), public what the public internet is, dial how the gateway reaches one,
	// and idle how long a tunnel may carry nothing: what a test replaces.
	reachable func(netip.Addr) bool
	public    func(netip.Addr) bool
	// probeReachable is whether the gateway's own probe may reach an address: what a session may
	// reach but for cfg.Deny, which names the deployment's own edge (ProbeEgress).
	probeReachable func(netip.Addr) bool
	dial           func(ctx context.Context, address string) (net.Conn, error)
	idle           time.Duration
	// head is how long a request's head may take, and exchange how long a plain request's body and
	// its answer may: what a test shortens.
	head, exchange time.Duration
	// probeRoots verifies the edge a session's egress probe is presented at (#1565): nil, the
	// system's roots, which a test replaces.
	probeRoots *x509.CertPool
}

// New is a gateway over cfg.
func New(cfg Config) (*Gateway, error) {
	if cfg.Registry == nil || cfg.Resolver == nil || cfg.Log == nil {
		return nil, errors.New("browsergateway: a gateway needs its registry, its resolver and its log")
	}

	deny := unmapped(cfg.Deny)

	g := &Gateway{cfg: cfg, slots: make(chan struct{}, maxConns), idle: tunnelIdle, head: headWait, exchange: exchangeWait}
	g.public = public
	g.reachable = func(a netip.Addr) bool {
		a = a.Unmap()

		if !g.public(a) || (cfg.IPv4Only && !a.Is4()) || denied(a, deny) {
			return false
		}

		return cfg.Held == nil || !cfg.Held(a)
	}
	// THE PROBE'S RULE IS A SESSION'S BUT FOR cfg.Deny, and nothing else of it.
	g.probeReachable = func(a netip.Addr) bool {
		a = a.Unmap()

		if !g.public(a) || (cfg.IPv4Only && !a.Is4()) {
			return false
		}

		return cfg.Held == nil || !cfg.Held(a)
	}
	g.dial = func(ctx context.Context, address string) (net.Conn, error) {
		return (&net.Dialer{Timeout: dialWait}).DialContext(ctx, "tcp", address)
	}

	return g, nil
}

// Serve serves l, a TLS listener under the gateway's own key, until ctx ends, which ends every
// connection it holds too; a connection past the gateway's bound is closed at once.
func (g *Gateway) Serve(ctx context.Context, l net.Listener) error {
	return g.serve(ctx, l, g.handle)
}

// serve accepts l's connections until ctx ends, each handled by handle within the gateway's bound.
func (g *Gateway) serve(ctx context.Context, l net.Listener, handle func(context.Context, net.Conn)) error {
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()

	var wg sync.WaitGroup
	defer wg.Wait()

	backoff := 5 * time.Millisecond

	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}

			// ANY OTHER FAILURE IS ASKED AGAIN, as a server does (descriptors run out, a peer resets),
			// backing off up to a second.
			time.Sleep(backoff)
			backoff = min(2*backoff, time.Second)

			continue
		}

		backoff = 5 * time.Millisecond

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

			handle(ctx, conn)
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
	refusedOrigin  refusal = "the origin's answer is not one the gateway carries"
)

func (r refusal) Error() string { return string(r) }

// capped reads at most n bytes from r before it answers an error: a head's bound, reset for each
// head and lifted for its body.
//
// Its own refusal past the bound is its clear word; without it the slice below would read nothing
// and bufio would refuse the head as making no progress, so no test tells the two apart.
type capped struct {
	r io.Reader
	n int64
}

var errHeadTooLarge = errors.New("browsergateway: a head longer than the gateway reads")

func (c *capped) Read(p []byte) (int, error) {
	if c.n <= 0 {
		return 0, errHeadTooLarge
	}

	if int64(len(p)) > c.n {
		p = p[:c.n]
	}

	n, err := c.r.Read(p)
	c.n -= int64(n)

	return n, err
}

func (c *capped) head() { c.n = maxHead }
func (c *capped) body() { c.n = math.MaxInt64 }

// handle is one connection: its session named, then its requests until one ends it. Its context
// ends with the gateway's, or when its session is forgotten, and either ends the connection and
// anything it reaches out with.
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

	cctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// AN UNKNOWN SESSION IS ANSWERED NOTHING: no 407 ever asks the browser for a credential.
	rule, release, err := g.cfg.Registry.claim(cred, conn, cancel)
	if err != nil {
		return
	}
	defer release()

	g.serveSession(cctx, conn, rule)
}

// serveSession serves conn's requests under rule, the session it was claimed for, until it ends or
// cctx does.
func (g *Gateway) serveSession(cctx context.Context, conn net.Conn, rule Rule) {
	stop := context.AfterFunc(cctx, func() { _ = conn.Close() })
	defer stop()

	in := &capped{r: conn}
	br := bufio.NewReaderSize(in, maxClientHello+1024)

	for first := true; ; first = false {
		wait := idleWait
		if first {
			wait = g.head
		}

		if err := conn.SetReadDeadline(time.Now().Add(wait)); err != nil {
			return
		}

		in.head()

		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}

		in.body()

		if req.Method == http.MethodConnect {
			g.connect(cctx, conn, br, req, rule)

			return
		}

		if !g.plain(cctx, conn, req, rule) {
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
// is not zero); an IPv6 address in brackets may name no port.
func parseAuthority(authority string, def uint16) (target, error) {
	host, port, err := net.SplitHostPort(authority)
	if err != nil {
		bracketed := strings.HasPrefix(authority, "[") && strings.HasSuffix(authority, "]")

		switch {
		case def == 0:
			return target{}, refusedForm
		case bracketed:
			host = authority[1 : len(authority)-1]
		case strings.Contains(authority, ":"):
			return target{}, refusedForm
		default:
			host = authority
		}

		port = strconv.Itoa(int(def))
	}

	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil || p == 0 || host == "" {
		return target{}, refusedForm
	}

	// ASCII ALONE, folded as ASCII: Unicode's case mapping (U+212A KELVIN SIGN to "k", U+0130 to
	// "i") would judge one name and send another, which Go's writer turns into punycode.
	for i := range len(host) {
		if host[i] >= 0x80 {
			return target{}, refusedForm
		}
	}

	return target{host: asciiLower(host), port: uint16(p)}, nil
}

// asciiLower is s with A to Z lower-cased and nothing else changed.
func asciiLower(s string) string {
	b := []byte(s)

	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}

	return string(b)
}

// ProbeEgress presents a session's egress probe at url from the gateway's own unit (#1565), so the
// edge records the address a session's traffic leaves from: url exactly cfg.ProbeOrigin and the
// probe's path, the edge's name resolved by the gateway's resolvers, and dialled as the gateway
// dials a session's origin. ITS ONE EXCEPTION TO WHAT A SESSION REACHES IS cfg.Deny, which names
// the deployment's own addresses and so its edge: lifted for whatever the configured name resolves
// to, whose certificate is verified as that name before the probe is sent. An address that is not
// public is refused it as a session's is (and, where Held is set, one this host holds; a
// deployment's gateway leaves that to its unit), and nothing a session asks for is judged by it.
// egressprobe.ErrRefused for a probe the edge records nothing for.
func (g *Gateway) ProbeEgress(ctx context.Context, url string, probe *egressprobe.Secret) error {
	if g.cfg.ProbeOrigin == "" || url != g.cfg.ProbeOrigin+egressprobe.Path {
		return errProbeURL
	}

	resolve := func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		// FULLY QUALIFIED, as every name the gateway resolves.
		return g.cfg.Resolver.LookupNetIP(ctx, network, host+".")
	}

	admit := func(a netip.Addr) error {
		if !g.probeReachable(a) {
			return errors.New("browsergateway: the edge's address is not public, or is this host's")
		}

		return nil
	}

	dial := func(ctx context.Context, to netip.AddrPort) (net.Conn, error) { return g.dial(ctx, to.String()) }

	return egressprobe.Present(ctx, egressprobe.Probe{URL: url, Secret: probe}, resolve, admit, dial, g.probeRoots)
}

// errProbeURL is a probe asked at anything but the configured edge's probe route.
var errProbeURL = errors.New("browsergateway: a probe is presented at its configured edge's probe route alone")

// judge answers the addresses a session may reach t at, in the order to try them: its name held to
// the rule before anything is resolved, resolved by the gateway, and only the admitted addresses
// kept. An address named literally is held as itself, and a listed session never names one.
func (g *Gateway) judge(ctx context.Context, t target, rule Rule) ([]netip.AddrPort, error) {
	if a, err := netip.ParseAddr(t.host); err == nil {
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

	network := "ip"
	if g.cfg.IPv4Only {
		network = "ip4"
	}

	// FULLY QUALIFIED, so no search domain of the host's makes it a name the rule never judged.
	addrs, err := g.cfg.Resolver.LookupNetIP(lctx, network, t.host+".")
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

// reach dials the first of addrs that answers, within one bound for them all: each the address
// judged, never a name. What it answers is closed once ctx ends.
func (g *Gateway) reach(ctx context.Context, addrs []netip.AddrPort) (net.Conn, func(), error) {
	rctx, cancel := context.WithTimeout(ctx, reachWait)
	defer cancel()

	for _, ap := range addrs {
		c, err := g.dial(rctx, ap.String())
		if err == nil {
			stop := context.AfterFunc(ctx, func() { _ = c.Close() })

			return c, func() { stop(); _ = c.Close() }, nil
		}

		if rctx.Err() != nil {
			break
		}
	}

	return nil, nil, refusedDial
}

// refuse answers a refusal and logs its kind, unless ctx has ended: a forgotten session's
// connection, or one the gateway's end closes, is written nothing more.
func (g *Gateway) refuse(ctx context.Context, conn net.Conn, why error) {
	if ctx.Err() != nil {
		return
	}

	g.cfg.Log.Info("the gateway refused a session's request", "why", why.Error())

	answer(conn, "HTTP/1.1 403 Forbidden\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
}

// badGateway answers an origin's answer the gateway will not carry, and logs its kind, unless ctx
// has ended.
func (g *Gateway) badGateway(ctx context.Context, conn net.Conn, why error) {
	if ctx.Err() != nil {
		return
	}

	g.cfg.Log.Info("the gateway refused an origin's answer", "why", why.Error())

	answer(conn, "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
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
// ways until either end closes or it carries nothing for its bound.
func (g *Gateway) connect(ctx context.Context, conn net.Conn, br *bufio.Reader, req *http.Request, rule Rule) {
	t, err := parseAuthority(req.Host, 0)
	if err != nil {
		g.refuse(ctx, conn, err)

		return
	}

	addrs, err := g.judge(ctx, t, rule)
	if err != nil {
		g.refuse(ctx, conn, err)

		return
	}

	origin, done, err := g.reach(ctx, addrs)
	if err != nil {
		g.refuse(ctx, conn, err)

		return
	}
	defer done()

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
			if ctx.Err() == nil {
				g.cfg.Log.Info("the gateway refused a session's tunnel", "why", refusedHello.Error())
			}

			return
		}
	}

	if err := conn.SetDeadline(time.Time{}); err != nil {
		return
	}

	g.splice(conn, br, origin)
}

// active is a writer that notes when it last carried a byte, as time since since on the monotonic
// clock, which a wall clock's step never moves.
type active struct {
	w     io.Writer
	since time.Time
	last  *atomic.Int64
}

func (a active) Write(p []byte) (int, error) {
	a.last.Store(int64(time.Since(a.since)))

	return a.w.Write(p)
}

// splice carries a tunnel both ways, what br already holds first, until either end ends or it has
// carried nothing either way for the gateway's idle bound; then both end.
func (g *Gateway) splice(conn net.Conn, br *bufio.Reader, origin net.Conn) {
	var last atomic.Int64

	since := time.Now()

	done := make(chan struct{}, 2)

	// EITHER WAY'S END ENDS BOTH, whatever it was: a tunnel's copy has no error but its end.
	go func() {
		_, _ = io.Copy(active{origin, since, &last}, br) //nolint:errcheck // its end is the tunnel's
		_ = origin.Close()
		done <- struct{}{}
	}()

	go func() {
		_, _ = io.Copy(active{conn, since, &last}, origin) //nolint:errcheck // its end is the tunnel's
		_ = conn.Close()
		done <- struct{}{}
	}()

	tick := time.NewTicker(max(g.idle/15, 10*time.Millisecond))
	defer tick.Stop()

	for {
		select {
		case <-done:
			_ = conn.Close()
			_ = origin.Close()
			<-done

			return
		case <-tick.C:
			if time.Since(since)-time.Duration(last.Load()) >= g.idle {
				_ = conn.Close()
				_ = origin.Close()
			}
		}
	}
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
		g.refuse(ctx, conn, refusedForm)

		return false
	}

	t, err := parseAuthority(req.URL.Host, 80)
	if err != nil {
		g.refuse(ctx, conn, err)

		return false
	}

	addrs, err := g.judge(ctx, t, rule)
	if err != nil {
		g.refuse(ctx, conn, err)

		return false
	}

	origin, done, err := g.reach(ctx, addrs)
	if err != nil {
		g.refuse(ctx, conn, err)

		return false
	}
	defer done()

	// THE BODY UNDER THE EXCHANGE'S BOUND, not its head's.
	if origin.SetDeadline(time.Now().Add(g.exchange)) != nil || conn.SetReadDeadline(time.Now().Add(g.exchange)) != nil {
		return false
	}

	keep := !req.Close

	// ITS HOST IS ITS AUTHORITY: Go's reader set req.Host to the absolute URL's host, whatever Host
	// line the request carried (RFC 7230, 5.4), or an intercepted request's reader set it to the name
	// judged (interceptedRequest), and req.Write sends it.
	stripHop(req.Header)
	req.Close = true // ONE REQUEST AN ORIGIN CONNECTION: each is judged and dialled alone.

	if _, ok := req.Header["User-Agent"]; !ok {
		req.Header["User-Agent"] = nil // nothing of Go's own is added
	}

	// NOTHING NEW WRITTEN TO AN ORIGIN once the session is seen forgotten: a forget landing after
	// this check is ended by the origin's own close, which it triggers.
	if ctx.Err() != nil {
		return false
	}

	if err := req.Write(origin); err != nil {
		return false
	}

	resp, err := g.response(origin, req)
	if err != nil {
		g.badGateway(ctx, conn, err)

		return false
	}
	defer resp.Body.Close()

	stripHop(resp.Header)

	// A BODY READ TO ITS ORIGIN'S END has no length the browser can frame it by, so it ends the
	// connection too (Go's Response.Write says so on a copy, which resp.Close would not show).
	untilEOF := resp.ContentLength < 0 && len(resp.TransferEncoding) == 0 && bodyAllowed(resp)
	// THE ORIGIN'S OWN CLOSE IS ITS HOP'S ALONE (the gateway asked for it): the browser's connection
	// is kept by the browser's own request.
	resp.Close = !keep || untilEOF

	if err := conn.SetWriteDeadline(time.Now().Add(g.exchange)); err != nil {
		return false
	}

	if err := resp.Write(conn); err != nil {
		return false
	}

	return !resp.Close
}

// response reads the origin's final answer to req: each head bounded, every interim answer (100
// Continue, 103 Early Hints) passed over, and an answer the gateway never carries refused (a 101,
// which a plain request never asks for, and a 407, which the browser would answer with a
// credential).
func (g *Gateway) response(origin net.Conn, req *http.Request) (*http.Response, error) {
	in := &capped{r: origin}
	br := bufio.NewReader(in)

	for {
		in.head()

		resp, err := http.ReadResponse(br, req)
		if err != nil {
			return nil, refusedOrigin
		}

		switch {
		case resp.StatusCode == http.StatusSwitchingProtocols, resp.StatusCode == http.StatusProxyAuthRequired:
			_ = resp.Body.Close()

			return nil, refusedOrigin
		case resp.StatusCode >= 100 && resp.StatusCode < 200:
			_ = resp.Body.Close()

			continue
		}

		in.body()

		return resp, nil
	}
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

// unmapped is deny with every IPv4 prefix written in IPv6's mapped form written as itself, so an
// address judged as itself is held to it.
func unmapped(deny []netip.Prefix) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(deny))

	for _, p := range deny {
		if a := p.Addr(); a.Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(a.Unmap(), p.Bits()-96)
		}

		out = append(out, p.Masked())
	}

	return out
}
