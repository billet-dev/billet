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
	"sync/atomic"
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

	// open holds the node's requests to remoteOpen at a time, each from its turn to its answer, and
	// turns its dials to remoteAtOnce, each to its handshake's end; both made at the first request.
	once  sync.Once
	open  chan struct{}
	turns chan struct{}
}

// remoteOpen is how many of a node's requests are open at its gateway at once, answers included: a
// share of its gateway's slots (maxRemoteConns), so a node starting its sessions together holds
// at most this many and leaves the rest to its gateway's other nodes.
const remoteOpen = maxRemoteConns / 4

// remoteAtOnce is how many of a node's dials are under way at once, each to its handshake's end,
// which keeps a node's burst from crowding its own address's share before it is admitted
// (maxRemoteConnsFrom). A dial the gateway closes before its handshake ends sent nothing, and is
// asked again (remoteRedials), so a share crowded for a moment delays a request rather than refusing it.
const remoteAtOnce = 3

// remoteRedials bounds how many times a dial that failed is asked again, the waits between them
// doubling from remoteRedialFirst: a gateway closing it unread for its address's share, or a gateway
// restarting, refusing it for a moment. A dial to a gateway that is not the one pinned is never.
const (
	remoteRedials     = 5
	remoteRedialFirst = 50 * time.Millisecond
)

// take waits for a place in ch, or ctx's end, answering the function that gives it back once.
func take(ctx context.Context, ch chan struct{}, what string) (func(), error) {
	select {
	case ch <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("browsergateway: waiting for %s to ask the gateway: %w", what, ctx.Err())
	}

	var once sync.Once

	giveBack := func() { once.Do(func() { <-ch }) }

	// A PLACE TAKEN AS ctx ENDED asks nothing.
	if err := ctx.Err(); err != nil {
		giveBack()

		return nil, fmt.Errorf("browsergateway: waiting for %s to ask the gateway: %w", what, err)
	}

	return giveBack, nil
}

// ask sends req and reads its answer: it holds one of the node's open requests until its answer,
// a probe excepted, and its dial one of its turns until its handshake is done. A probe's deadline is
// its session's start's, set before it asks, so it never waits for another request's answer; how
// many a node presents at once is bounded by how many sessions it starts at once.
func (c *RemoteControl) ask(ctx context.Context, req controlRequest) (controlAnswer, error) {
	if c.Key == nil {
		return controlAnswer{}, errors.New("browsergateway: no key to present to the gateway")
	}

	c.once.Do(func() {
		c.open = make(chan struct{}, remoteOpen)
		c.turns = make(chan struct{}, remoteAtOnce)
	})

	if req.Op != opProbe {
		closeOpen, err := take(ctx, c.open, "an open request")
		if err != nil {
			return controlAnswer{}, err
		}
		defer closeOpen()
	}

	giveBack, err := take(ctx, c.turns, "a turn")
	if err != nil {
		return controlAnswer{}, err
	}

	defer giveBack()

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

	conn, err := c.dial(cctx, dialer)

	giveBack()

	if err != nil {
		return controlAnswer{}, fmt.Errorf("browsergateway: reach the gateway's control channel at %s: %w", c.Address, err)
	}
	defer conn.Close()

	if d, ok := cctx.Deadline(); ok {
		if err := conn.SetDeadline(d); err != nil {
			return controlAnswer{}, err
		}
	}

	// ctx ENDING ENDS THE CONNECTION, not only its dial: an answer it no longer waits for is not read.
	stop := context.AfterFunc(cctx, func() { _ = conn.Close() })
	defer stop()

	b, err := json.Marshal(req)
	if err != nil {
		return controlAnswer{}, err
	}

	if _, err := conn.Write(append(b, '\n')); err != nil {
		return controlAnswer{}, cancelled(cctx, fmt.Errorf("browsergateway: ask the gateway: %w", err))
	}

	ans, err := readControlWithin[controlAnswer](conn, maxAnswer)
	if err != nil {
		return controlAnswer{}, cancelled(cctx, err)
	}

	return controlAnswerErr(ans)
}

// cancelled is err, or, where ctx ended and closed the connection under it, ctx's end said with it:
// a cancel is never read as the gateway's fault.
func cancelled(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%w (%w)", ctx.Err(), err)
	}

	return err
}

// dial reaches the gateway, asking again a dial that ended before its handshake (its connection
// closed by a gateway whose share for this address is full for the moment), which sent nothing: never
// one refused as not the gateway, and never past ctx.
func (c *RemoteControl) dial(ctx context.Context, dialer *tls.Dialer) (net.Conn, error) {
	wait := remoteRedialFirst

	for attempt := 0; ; attempt++ {
		conn, err := dialer.DialContext(ctx, "tcp", c.Address)

		switch {
		case err == nil || errors.Is(err, ErrNotTheGateway):
			return conn, err
		case ctx.Err() != nil:
			return nil, cancelled(ctx, err)
		case attempt == remoteRedials:
			return nil, err
		}

		t := time.NewTimer(wait)

		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()

			return nil, cancelled(ctx, err)
		}

		wait *= 2
	}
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
	id, _, err := c.admitted(ctx)

	return id, err
}

// Admitted is the name the gateway admits this node's key under, which its sessions are held under.
func (c *RemoteControl) Admitted(ctx context.Context) (string, error) {
	_, name, err := c.admitted(ctx)

	return name, err
}

// admitted asks the gateway's identity, held to the pin, and the name it admits this node under.
func (c *RemoteControl) admitted(ctx context.Context) ([32]byte, string, error) {
	var id [32]byte

	ans, err := c.ask(ctx, controlRequest{Op: opIdentity})
	if err != nil {
		return id, "", err
	}

	d, ok := parseDigest(ans.Identity)
	if !ok {
		return id, "", fmt.Errorf("%w: an identity that is not one", ErrControl)
	}

	id = d

	if subtle.ConstantTimeCompare(id[:], c.Pin[:]) != 1 {
		return id, "", fmt.Errorf("%w: it answers an identity other than the key it presented", ErrNotTheGateway)
	}

	if ans.Node == "" {
		return id, "", fmt.Errorf("%w: it names no node it admits this one as", ErrControl)
	}

	return id, ans.Node, nil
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
// public addresses, which a remote node's refusals are proved against. A registration is made under
// the admission that judged it, and Replace swaps the table only once no such registration is under
// way, so no node a reload removed registers anything once its sessions are forgotten.
type Admission struct {
	mu     sync.RWMutex
	keys   map[[32]byte]string
	public []netip.Addr

	// peek is keys as last swapped, read without the lock by a connection deciding its bound and
	// whether its address's count is given back: never waiting behind a reload, and never judging.
	peek atomic.Pointer[map[[32]byte]string]
}

// NewAdmission admits keys, each to its node's name, with public this host's public addresses.
func NewAdmission(keys map[[32]byte]string, public []netip.Addr) *Admission {
	m := maps.Clone(keys)
	a := &Admission{keys: m, public: slices.Clone(public)}

	// ITS OWN POINTER TO THE MAP, never to the field Replace assigns.
	a.peek.Store(&m)

	return a
}

// Replace admits keys and public from now, and forgets in reg every session of a node it no longer
// names, answering those nodes' names. The table is swapped under the write lock, which no request
// judged by the old one still holds, so every registration a removed node made is in reg by then;
// its sessions are forgotten after the lock is let go, since no request judged by the new table is
// that node's, and a forget closes connections, which may wait on their peers.
func (a *Admission) Replace(reg *Registry, keys map[[32]byte]string, public []netip.Addr) []string {
	a.mu.Lock()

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

	m := maps.Clone(keys)
	a.keys, a.public = m, slices.Clone(public)
	a.peek.Store(&m)
	a.mu.Unlock()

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

// unlistedWait bounds a peer's request when its key is not listed: it is answered not admitted, and
// holds its slot no longer than this.
const unlistedWait = time.Second

// maxRemoteConnsPerNode is how many of the gateway's slots one admitted node may hold at once, its
// answers among them, whatever its own client holds itself to: room for a node's open requests and
// the probes of its session starts, and always some for the gateway's other nodes.
const maxRemoteConnsPerNode = maxRemoteConns * 3 / 4

// maxRemoteConnsFrom is how many remote connections one address may hold before it is admitted (its
// handshake, or a key the file does not list), so no one address, a node removed but still let
// through among them, takes every slot. It is a share an address has, not a host: one holding many
// addresses holds many shares, and the security group in front of control_listen is what keeps
// out anything but the deployment's nodes. An admitted node's connections are counted against its
// own share of the gateway (maxRemoteConnsPerNode) instead, from its handshake.
const maxRemoteConnsFrom = 8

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

	var (
		mu   sync.Mutex
		from = map[netip.Addr]int{}
	)

	// let go is one connection's count of its address given back, the entry gone at none.
	letGo := func(peer netip.Addr) {
		mu.Lock()
		defer mu.Unlock()

		from[peer]--
		if from[peer] <= 0 {
			delete(from, peer)
		}
	}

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

		peer := remoteSource(conn)

		mu.Lock()
		crowded := from[peer] >= maxRemoteConnsFrom
		if !crowded {
			from[peer]++
		}
		mu.Unlock()

		if crowded {
			_ = conn.Close()

			continue
		}

		select {
		case slots <- struct{}{}:
		default:
			// BOUNDED, as the socket's peers are by their kernel's: one too many is closed unread.
			_ = conn.Close()

			letGo(peer)

			continue
		}

		wg.Go(func() {
			var once sync.Once

			admitted := func() { once.Do(func() { letGo(peer) }) }

			defer func() {
				<-slots
				admitted()
			}()

			s.handleTLS(ctx, conn, admitted)
		})
	}
}

// remoteSource is where conn's peer is counted from: its own address, never a prefix, since a cloud
// subnet's nodes share one IPv6 /64 and a node's own turns already keep it from crowding itself;
// the zero address for a peer that is not TCP's. Nodes behind one NAT address share its share.
func remoteSource(conn net.Conn) netip.Addr {
	a, ok := conn.RemoteAddr().(*net.TCPAddr)
	if !ok {
		return netip.Addr{}
	}

	return a.AddrPort().Addr().Unmap()
}

// handleTLS is one remote connection: its handshake within handshakeWait, then its node's share of
// the gateway taken by the key's peeked name and its address's count given back through admitted (a
// key not listed, or a node past its share, keeping its address's count and reading within
// unlistedWait), its request read with no lock held, then its admission decided, and a registration
// made, under the admission's read lock, so a reload's swap comes before or after them both. Every other request is
// carried out after the lock is let go, a refusals proof and a probe among them: a probe asked by a
// node a reload removed as it ran is still presented, recording at the edge only the gateway's own
// address, which every probe does.
func (s *ControlServer) handleTLS(ctx context.Context, raw net.Conn, admitted func()) {
	defer raw.Close()

	conn, ok := raw.(*tls.Conn)
	if !ok {
		return
	}

	if err := conn.SetDeadline(time.Now().Add(handshakeWait)); err != nil {
		return
	}

	if err := conn.HandshakeContext(ctx); err != nil {
		s.Log.Debug("the gateway's remote control channel refused a peer at its handshake")

		return
	}

	peers := conn.ConnectionState().PeerCertificates
	if len(peers) != 1 {
		return
	}

	key := KeyDigest(peers[0])

	wait := controlWait

	// ITS NODE'S SHARE COUNTED FROM THE PEEK, before anything is read, so connections a node holds
	// silent count against it as its requests do; one past the share keeps its address's count and
	// an unlisted peer's second, and is answered busy.
	counted := ""

	defer func() {
		if counted != "" {
			s.closeRemote(counted)
		}
	}()

	peekedName, listed := s.Remote.peeked(key)

	busyAtPeek := false

	switch {
	case !listed:
		wait = unlistedWait
	case s.openRemote(peekedName):
		counted = peekedName

		admitted()
	default:
		busyAtPeek = true
		wait = unlistedWait
	}

	if err := conn.SetDeadline(time.Now().Add(wait)); err != nil {
		return
	}

	req, readErr := readControl[controlRequest](conn)

	if s.read != nil {
		s.read()
	}

	// JUDGED, AND A REGISTRATION MADE, UNDER ONE READ LOCK: what a registration adds is to the
	// admission as it stands, never one a reload has swapped since.
	s.Remote.mu.RLock()

	name, ok := s.Remote.keys[key]
	public := s.Remote.public

	var ans controlAnswer

	// A REGISTRATION ALONE IS MADE UNDER THE LOCK: what else a request does adds nothing a removed
	// node could keep, and a forget closes connections, which may wait on their peers.
	// ONE NODE'S SHARE, counted at the peek or, for a node listed only since, once it is judged, and
	// always before anything is registered: a request past it is refused and registers nothing.
	busy := busyAtPeek && ok

	if ok && readErr == nil && !busy && counted == "" {
		if s.openRemote(name) {
			counted = name
		} else {
			busy = true
		}
	}

	if ok && readErr == nil && !busy && req.Op == opRegister {
		ans = s.answer(RemoteRegistrant(name), req)
	}

	if s.judged != nil {
		s.judged()
	}

	s.Remote.mu.RUnlock()

	// WHAT THE GATEWAY HOLDS AND RUNS IS NEVER ANSWERED A REMOTE NODE, nor waited for: respond refuses
	// it, and an applied request is not held behind a reload under way.
	if ok && readErr == nil && !busy && req.Op != opRegister && req.Op != opHeld && req.Op != opApplied {
		ans = s.answer(RemoteRegistrant(name), req)
		if req.Op == opIdentity && ans.Error == "" {
			ans.Node = name
		}
	}

	if s.answered != nil {
		s.answered()
	}

	// ADMITTED AFTER A PEEK THAT DID NOT LIST IT (a reload between them): its answer has the bound an
	// admitted request has, not an unlisted one's second.
	if ok && !listed && counted != "" {
		admitted()

		if err := conn.SetDeadline(time.Now().Add(controlWait)); err != nil {
			return
		}
	}

	switch {
	case busy:
		s.Log.Info("the gateway's remote control channel refused a node holding as many of its slots as one may",
			"node", name)

		if err := conn.SetDeadline(time.Now().Add(unlistedWait)); err != nil {
			return
		}

		writeControl(conn, controlAnswer{Error: controlRefusedBusy})
	case !ok:
		s.Log.Info("the gateway's remote control channel refused a peer it does not admit")

		// ITS REFUSAL WRITTEN WITHIN A BOUND OF ITS OWN: the read's, spent waiting on a silent peer,
		// would fail the write.
		if err := conn.SetDeadline(time.Now().Add(unlistedWait)); err != nil {
			return
		}

		writeControl(conn, controlAnswer{Error: controlRefusedPeer})
	case readErr != nil:
		s.Log.Info("the gateway's control channel refused a request", "why", controlRefusedRequest)

		if err := conn.SetDeadline(time.Now().Add(unlistedWait)); err != nil {
			return
		}

		writeControl(conn, controlAnswer{Error: controlRefusedRequest})
	default:
		s.respond(ctx, conn, req, ans, public, true)
	}
}

// Lookup is the name key is admitted under, read under the admission's lock.
func (a *Admission) Lookup(key [32]byte) (string, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()

	name, ok := a.keys[key]

	return name, ok
}

// peeked is the name key was admitted under as the table was last swapped, read without the lock;
// an Admission never swapped admits nothing.
func (a *Admission) peeked(key [32]byte) (string, bool) {
	m := a.peek.Load()
	if m == nil {
		return "", false
	}

	name, ok := (*m)[key]

	return name, ok
}

// Public is this host's public addresses as the admission names them now.
func (a *Admission) Public() []netip.Addr {
	a.mu.RLock()
	defer a.mu.RUnlock()

	return slices.Clone(a.public)
}

// openRemote counts one more open request of name's, answering false where name already holds
// maxRemoteConnsPerNode.
func (s *ControlServer) openRemote(name string) bool {
	s.openMu.Lock()
	defer s.openMu.Unlock()

	if s.openBy == nil {
		s.openBy = map[string]int{}
	}

	if s.openBy[name] >= maxRemoteConnsPerNode {
		return false
	}

	s.openBy[name]++

	return true
}

// closeRemote counts one of name's open requests ended.
func (s *ControlServer) closeRemote(name string) {
	s.openMu.Lock()
	defer s.openMu.Unlock()

	s.openBy[name]--
	if s.openBy[name] <= 0 {
		delete(s.openBy, name)
	}
}
