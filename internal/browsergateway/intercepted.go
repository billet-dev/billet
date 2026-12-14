package browsergateway

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"time"
)

// Intercepted is a connection a node's rule redirected to the gateway (#1641): its guest opened it
// to an address and port of its own choosing, and the node's listener knows the port.
type Intercepted interface {
	net.Conn
	// OriginalPort is the port the guest's connection was opened to.
	OriginalPort() (uint16, error)
}

// smtpPort is mail's port, which no intercepted connection reaches.
const smtpPort = 25

// refusedIntercepted is an intercepted connection that is neither a TLS ClientHello naming its
// server nor a plain HTTP request: could-not-tell, which is never carried.
var refusedIntercepted = refusal("an intercepted connection that names no host the gateway can read")

// ServeIntercepted serves l, a listener a node redirects one session's TCP to and nothing else
// (#1641), each connection the session d names. Its guest chose the address it opened the
// connection to, which the gateway never trusts: a connection is named by its own first bytes,
// the server name its TLS ClientHello names or each plain request's Host, judged by the session's
// rule as a proxied request's name is, and carried to where the gateway itself resolves that name,
// on the port the guest asked for. A connection whose first bytes name nothing the gateway can read
// (ECH, a protocol that is neither TLS nor HTTP, an address in place of a name) is refused.
func (g *Gateway) ServeIntercepted(ctx context.Context, l net.Listener, d Digest) error {
	return g.serve(ctx, l, func(ctx context.Context, conn net.Conn) {
		defer conn.Close()

		ic, ok := conn.(Intercepted)
		if !ok {
			return
		}

		// NO MAIL: a browser speaks none, and a host's own refusal of a guest's port 25 sees nothing
		// the node re-originates.
		port, err := ic.OriginalPort()
		if err != nil || port == 0 || port == smtpPort {
			return
		}

		cctx, cancel := context.WithCancel(ctx)
		defer cancel()

		// AN UNKNOWN SESSION IS ANSWERED NOTHING.
		rule, release, err := g.cfg.Registry.claimDigest(d, conn, cancel)
		if err != nil {
			return
		}
		defer release()

		g.serveIntercepted(cctx, conn, rule, port)
	})
}

// serveIntercepted serves an intercepted connection under rule: a TLS one tunnelled by its server
// name, a plain one request by request by each one's Host.
func (g *Gateway) serveIntercepted(cctx context.Context, conn net.Conn, rule Rule, port uint16) {
	stop := context.AfterFunc(cctx, func() { _ = conn.Close() })
	defer stop()

	in := &capped{r: conn}
	br := bufio.NewReaderSize(in, maxClientHello+1024)

	if err := conn.SetReadDeadline(time.Now().Add(helloWait)); err != nil {
		return
	}

	in.head()

	first, err := br.Peek(1)
	if err != nil {
		return
	}

	if first[0] == recordHandshake {
		g.tunnelIntercepted(cctx, conn, in, br, rule, port)

		return
	}

	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}

		in.body()

		if !g.interceptedRequest(cctx, conn, req, rule, port) {
			return
		}

		if err := conn.SetReadDeadline(time.Now().Add(idleWait)); err != nil {
			return
		}

		in.head()
	}
}

// tunnelIntercepted carries a TLS connection to the server its ClientHello names, judged by rule,
// on port: the hello read and not consumed, so the origin receives it whole.
func (g *Gateway) tunnelIntercepted(cctx context.Context, conn net.Conn, in *capped, br *bufio.Reader, rule Rule,
	port uint16,
) {
	name, err := serverName(br)
	if err != nil {
		g.refuseIntercepted(cctx, refusedHello)

		return
	}

	addrs, err := g.judge(cctx, target{host: name, port: port}, rule)
	if err != nil {
		g.refuseIntercepted(cctx, err)

		return
	}

	origin, done, err := g.reach(cctx, addrs)
	if err != nil {
		g.refuseIntercepted(cctx, err)

		return
	}
	defer done()

	if err := conn.SetDeadline(time.Time{}); err != nil {
		return
	}

	// ITS BODY UNBOUNDED, as a CONNECT's: the head's bound was the hello's alone.
	in.body()

	g.splice(conn, br, origin)
}

// interceptedRequest carries one plain request in origin form, its authority its Host's name on
// port, the one the connection was opened to, as a proxied plain request is carried, answering
// whether the connection may carry another. A CONNECT, an absolute form, an upgrade, or a Host
// naming another port (which would have the node dial a port the guest never opened, mail's among
// them) is refused: an intercepted connection asks its origin, not a proxy.
func (g *Gateway) interceptedRequest(cctx context.Context, conn net.Conn, req *http.Request, rule Rule, port uint16) bool {
	if req.Method == http.MethodConnect || req.URL == nil || req.URL.Host != "" || req.Host == "" {
		g.refuse(cctx, conn, refusedIntercepted)

		return false
	}

	t, err := parseAuthority(req.Host, port)
	if err != nil || t.port != port {
		g.refuse(cctx, conn, refusedIntercepted)

		return false
	}

	// THE NAME JUDGED IS THE NAME SENT, never the Host line as written (brackets, case, a port spelled
	// another way), with the port where the line named one.
	_, _, named := net.SplitHostPort(req.Host)
	req.URL.Scheme, req.URL.Host = "http", net.JoinHostPort(t.host, strconv.Itoa(int(port)))

	req.Host = t.host
	if named == nil {
		req.Host = req.URL.Host
	}

	return g.plain(cctx, conn, req, rule)
}

// refuseIntercepted logs an intercepted connection's refusal by its kind, unless ctx has ended;
// nothing is answered, since what the guest opened speaks TLS, not HTTP.
func (g *Gateway) refuseIntercepted(ctx context.Context, why error) {
	if ctx.Err() != nil {
		return
	}

	r, ok := errors.AsType[refusal](why)
	if !ok {
		r = refusedIntercepted
	}

	g.cfg.Log.Info("the gateway refused an intercepted connection", "why", r.Error())
}
