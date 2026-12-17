package browsergateway

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/egressprobe"
)

// KeyDigest is the SHA-256 of a certificate's public key, as a gateway's identity and a node's key
// are both pinned by (#2200).
func KeyDigest(cert *x509.Certificate) [32]byte {
	return sha256.Sum256(cert.RawSubjectPublicKeyInfo)
}

// pinned is a VerifyConnection that admits a peer whose one certificate's key is want: no chain, no
// name and no expiry is trusted, the key alone, as a session's grant pins the gateway's. It runs on
// every connection, a resumed one too, which VerifyPeerCertificate does not.
func pinned(want [32]byte) func(tls.ConnectionState) error {
	return func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) != 1 {
			return fmt.Errorf("%w: it presented %d certificates, not one", ErrNotTheGateway, len(cs.PeerCertificates))
		}

		if got := KeyDigest(cs.PeerCertificates[0]); subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			return fmt.Errorf("%w: its key is %s, not the %s this node pins", ErrNotTheGateway,
				hex.EncodeToString(got[:]), hex.EncodeToString(want[:]))
		}

		return nil
	}
}

// RemoteControl is a node's end of a gateway's control channel on another host (#2200): TLS 1.3 to
// Address, the gateway held to the key Pin names, this node presenting the key Key gives, read
// at every request so a promoted key is the next one presented. It speaks the protocol Control does.
type RemoteControl struct {
	Address string
	Pin     [32]byte
	Key     func() (tls.Certificate, error)
}

// ask sends req and reads its answer.
func (c *RemoteControl) ask(ctx context.Context, req controlRequest) (controlAnswer, error) {
	if c.Key == nil {
		return controlAnswer{}, errors.New("browsergateway: no key to present to the gateway")
	}

	cert, err := c.Key()
	if err != nil {
		return controlAnswer{}, fmt.Errorf("browsergateway: this node's key for the gateway: %w", err)
	}

	cctx, cancel := context.WithTimeout(ctx, controlWait)
	defer cancel()

	dialer := &tls.Dialer{Config: &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert},
		// THE KEY ALONE, by VerifyConnection: no chain or name is trusted.
		InsecureSkipVerify: true, //nolint:gosec // G402: the peer is held to its pinned key below
		VerifyConnection:   pinned(c.Pin),
	}}

	conn, err := dialer.DialContext(cctx, "tcp", c.Address)
	if err != nil {
		return controlAnswer{}, fmt.Errorf("browsergateway: reach the gateway's control channel at %s: %w", c.Address, err)
	}
	defer conn.Close()

	if d, ok := cctx.Deadline(); ok {
		if err := conn.SetDeadline(d); err != nil {
			return controlAnswer{}, err
		}
	}

	b, err := json.Marshal(req)
	if err != nil {
		return controlAnswer{}, err
	}

	if _, err := conn.Write(append(b, '\n')); err != nil {
		return controlAnswer{}, fmt.Errorf("browsergateway: ask the gateway: %w", err)
	}

	ans, err := readControlWithin[controlAnswer](conn, maxAnswer)
	if err != nil {
		return controlAnswer{}, err
	}

	return controlAnswerErr(ans)
}

// Register registers the session d names with the gateway, as Control's does.
func (c *RemoteControl) Register(ctx context.Context, d Digest, hosts []string) error {
	return register(ctx, c.ask, d, hosts)
}

// Forget has the gateway forget the session d names, as Control's does.
func (c *RemoteControl) Forget(ctx context.Context, d Digest) error {
	_, err := c.ask(ctx, controlRequest{Op: opForget, Digest: hex.EncodeToString(d[:])})

	return err
}

// Registered is every session this node holds at the gateway.
func (c *RemoteControl) Registered(ctx context.Context) ([]Digest, error) {
	return registered(ctx, c.ask)
}

// Probe has the gateway present a session's egress probe at its edge, as Control's does.
func (c *RemoteControl) Probe(ctx context.Context, url string, probe *egressprobe.Secret) error {
	return presentProbe(ctx, c.ask, url, probe)
}

// Refusals asks the gateway to prove what it cannot reach from inside its own unit, against the
// public addresses its own file names, since this node cannot know them.
func (c *RemoteControl) Refusals(ctx context.Context) ([]Refusal, error) {
	return askRefusals(ctx, c.ask, controlRequest{Op: opRefusals})
}

// Identity is the gateway's identity as it answers it, which must be the one this node pins: the
// handshake proved the key, and an answer naming another is refused.
func (c *RemoteControl) Identity(ctx context.Context) ([32]byte, error) {
	id, err := identity(ctx, c.ask)
	if err != nil {
		return id, err
	}

	if subtle.ConstantTimeCompare(id[:], c.Pin[:]) != 1 {
		return id, fmt.Errorf("%w: it answers an identity other than the key it presented", ErrNotTheGateway)
	}

	return id, nil
}

// ErrNotAdmitted is a gateway's answer that this node's key is not one its file lists (#2200).
var ErrNotAdmitted = errors.New("browsergateway: the gateway does not admit this node's key")

// handshakeWait bounds a remote peer's TLS handshake, apart from its request's controlWait, so a
// peer that never completes one holds a slot for no longer.
const handshakeWait = 3 * time.Second

// maxRemoteConns is how many remote connections the gateway serves at once; one past it is closed
// unread.
const maxRemoteConns = 64

// Admission is which nodes a gateway's remote control channel admits (#2200): each by the SHA-256 of
// its key's public key, under its name, the registrant its sessions are held under, and this host's
// public addresses, which a remote node's refusals are proved against. A request is answered under
// the admission it was admitted by, and Replace waits for every such request, so no node a reload
// removed registers anything once its sessions are forgotten.
type Admission struct {
	mu     sync.RWMutex
	keys   map[[32]byte]string
	public []netip.Addr
}

// NewAdmission admits keys, each to its node's name, with public this host's public addresses.
func NewAdmission(keys map[[32]byte]string, public []netip.Addr) *Admission {
	return &Admission{keys: maps.Clone(keys), public: slices.Clone(public)}
}

// Replace admits keys and public from now, and forgets in reg every session of a node it no longer
// names, answering those nodes' names: under the write lock, so no request admitted before it is
// still being answered, and none admitted after it is a removed node's.
func (a *Admission) Replace(reg *Registry, keys map[[32]byte]string, public []netip.Addr) []string {
	a.mu.Lock()
	defer a.mu.Unlock()

	kept := map[string]bool{}
	for _, name := range keys {
		kept[name] = true
	}

	var removed []string

	for _, name := range a.keys {
		if !kept[name] && !slices.Contains(removed, name) {
			removed = append(removed, name)
		}
	}

	slices.Sort(removed)

	a.keys, a.public = maps.Clone(keys), slices.Clone(public)

	for _, name := range removed {
		registrant := RemoteRegistrant(name)
		for _, d := range reg.Registered(registrant) {
			reg.Forget(registrant, d)
		}
	}

	return removed
}

// RemoteRegistrant is the registrant a remote node's sessions are held under.
func RemoteRegistrant(name string) string { return "node:" + name }

// ServeTLS serves the control channel to nodes on other hosts on l, a listener whose connections
// are TLS under the gateway's key asking each peer for a certificate, until ctx ends: each peer is
// the node Remote names its key for, and its registrant RemoteRegistrant of that name.
func (s *ControlServer) ServeTLS(ctx context.Context, l net.Listener) error {
	if s.Registry == nil || s.Remote == nil || s.Log == nil {
		return errors.New("browsergateway: a remote control server needs its registry, its admission and its log")
	}

	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()

	var wg sync.WaitGroup
	defer wg.Wait()

	slots := make(chan struct{}, maxRemoteConns)

	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}

			s.Log.Warn("the gateway's remote control channel could not accept", "error", err)
			time.Sleep(10 * time.Millisecond)

			continue
		}

		select {
		case slots <- struct{}{}:
		default:
			_ = conn.Close()

			continue
		}

		wg.Go(func() {
			defer func() { <-slots }()
			s.handleTLS(ctx, conn)
		})
	}
}

// handleTLS is one remote connection: its handshake within handshakeWait, its peer named by its
// key, then one request answered within controlWait, under the admission it was admitted by.
func (s *ControlServer) handleTLS(ctx context.Context, raw net.Conn) {
	defer raw.Close()

	conn, ok := raw.(*tls.Conn)
	if !ok {
		return
	}

	if err := conn.SetDeadline(time.Now().Add(handshakeWait)); err != nil {
		return
	}

	if err := conn.HandshakeContext(ctx); err != nil {
		s.Log.Info("the gateway's remote control channel refused a peer at its handshake")

		return
	}

	if err := conn.SetDeadline(time.Now().Add(controlWait)); err != nil {
		return
	}

	peers := conn.ConnectionState().PeerCertificates
	if len(peers) != 1 {
		return
	}

	s.Remote.mu.RLock()
	defer s.Remote.mu.RUnlock()

	name, ok := s.Remote.keys[KeyDigest(peers[0])]
	if !ok {
		s.Log.Info("the gateway's remote control channel refused a peer it does not admit")

		// ITS REQUEST READ FIRST, unanswered: a close with it unread resets the connection, and the
		// peer would read the reset rather than the refusal.
		if _, err := readControl[controlRequest](conn); err != nil {
			return
		}

		writeControl(conn, controlAnswer{Error: controlRefusedPeer})

		return
	}

	s.serve(ctx, conn, RemoteRegistrant(name), s.Remote.public, true)
}
