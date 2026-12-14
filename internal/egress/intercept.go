package egress

import (
	"context"
	"errors"
	"net"
	"net/netip"
)

// Interceptor serves a listed browser guest's redirected TCP (#1641): browsergateway's
// NodeInterceptor. The guest's chain sends every TCP connection it opens to an address its names
// answered to l, a listener on its gateway that takes only the guest's own subnet's connections,
// each of which knows the port it was opened to (OriginalPort). Serve holds them to the guest
// key's hosts, resolved by upstream (the resolver its own names were answered by), refusing what
// refused answers whatever its list (its chain's refusals as its rules hold them when it is asked:
// the internal ranges, the host's own addresses and networks, the operator's deny list and the
// node's own public addresses, read anew as a sweep rewrites them), until ctx ends or the func it
// answers is called, which closes l and returns once nothing of it runs.
type Interceptor interface {
	Serve(ctx context.Context, key string, hosts []string, upstream netip.AddrPort, refused func(netip.Addr) bool,
		l net.Listener) func()
}

// WithInterceptor serves every listed browser guest's intercepted TCP through i (#1641). A host with
// none attaches no such guest: its list would hold only by the address a connection was opened to.
func WithInterceptor(i Interceptor) Option {
	return func(h *Host) { h.intercept = i }
}

// errNoInterceptor is a listed browser guest on a host that serves no gateway for its TCP.
var errNoInterceptor = errors.New("egress: this host serves no gateway that holds a browser session's TCP to its " +
	"allowed hosts by the name each connection carries (#1641)")

// interceptListener is a guest's intercept listener: a connection from outside its subnet is
// closed unanswered, since only its own chain's redirect reaches the port.
type interceptListener struct {
	*net.TCPListener
	clients netip.Prefix
}

// Accept answers the next connection from the guest's subnet, as one that knows its original port.
func (l interceptListener) Accept() (net.Conn, error) {
	for {
		c, err := l.AcceptTCP()
		if err != nil {
			return nil, err
		}

		if from, ok := c.RemoteAddr().(*net.TCPAddr); ok && l.clients.Contains(from.AddrPort().Addr().Unmap()) {
			return interceptedConn{TCPConn: c}, nil
		}

		_ = c.Close()
	}
}

// interceptedConn is a redirected connection, which knows the port its guest opened it to.
type interceptedConn struct {
	*net.TCPConn
}

// OriginalPort is the port the guest opened the connection to, as its redirect's translation
// recorded it.
func (c interceptedConn) OriginalPort() (uint16, error) { return originalPort(c.TCPConn) }
