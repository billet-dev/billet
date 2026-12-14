package browsergateway

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
)

// Sources names a session by the address its connections come from, for `billet dev browsers`
// alone (#1031): its sessions are containers on a Docker network only they and the gateway are on,
// which has no credential to send, and whose addresses Docker assigns. An address is one session's
// at a time: binding one another session holds is refused, never overwritten, and a session's
// address is unbound before its container leaves the network. A deployment's gateway never serves
// by source: its sessions name themselves by their credentials (Serve).
type Sources struct {
	mu     sync.Mutex
	byAddr map[netip.Addr]Digest
}

// NewSources is an address book naming no session.
func NewSources() *Sources { return &Sources{byAddr: map[netip.Addr]Digest{}} }

// ErrSourceHeld is an address another session holds.
var ErrSourceHeld = errors.New("browsergateway: an address another session holds")

// Bind names d's session as a's: asked again for the same session, nothing changes; refused with
// ErrSourceHeld while another session holds a.
func (s *Sources) Bind(a netip.Addr, d Digest) error {
	a = a.Unmap()
	if !a.IsValid() {
		return errors.New("browsergateway: no address to bind")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if held, ok := s.byAddr[a]; ok && held != d {
		return ErrSourceHeld
	}

	s.byAddr[a] = d

	return nil
}

// Unbind forgets that a names d's session, and nothing another session holds.
func (s *Sources) Unbind(a netip.Addr, d Digest) {
	a = a.Unmap()

	s.mu.Lock()
	defer s.mu.Unlock()

	if held, ok := s.byAddr[a]; ok && held == d {
		delete(s.byAddr, a)
	}
}

// of is the session a names.
func (s *Sources) of(a netip.Addr) (Digest, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	d, ok := s.byAddr[a.Unmap()]

	return d, ok
}

// ServeSources serves l, a plain listener only `billet dev browsers`' containers reach (#1031), each
// connection's session named by its source address in sources and claimed in the registry as Serve
// claims one by its credential; a connection from an address naming no session is answered
// nothing. What a session reaches is judged exactly as Serve judges it.
func (g *Gateway) ServeSources(ctx context.Context, l net.Listener, sources *Sources) error {
	if sources == nil {
		return errors.New("browsergateway: serving by source needs its address book")
	}

	return g.serve(ctx, l, func(ctx context.Context, conn net.Conn) {
		defer conn.Close()

		ap, err := netip.ParseAddrPort(conn.RemoteAddr().String())
		if err != nil {
			return
		}

		d, ok := sources.of(ap.Addr())
		if !ok {
			return
		}

		cctx, cancel := context.WithCancel(ctx)
		defer cancel()

		rule, release, err := g.cfg.Registry.claimDigest(d, conn, cancel)
		if err != nil {
			return
		}
		defer release()

		g.serveSession(cctx, conn, rule)
	})
}
