package browsergateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/egressprobe"
)

// testKey is a fresh key and a self-signed certificate of it, as both a gateway and a node make
// theirs, and the SHA-256 of its public key.
func testKey(t *testing.T, usage x509.ExtKeyUsage) (tls.Certificate, [32]byte) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, KeyDigest(cert)
}

// remoteRig is a gateway's remote control channel on loopback TCP, under a key of its own, as the
// gateway's assembly listens: TLS 1.3, every peer asked for a certificate, no session ticket.
type remoteRig struct {
	reg       *Registry
	admission *Admission
	server    *ControlServer
	addr      string
	identity  [32]byte

	mu     sync.Mutex
	proved [][]netip.Addr
	// slow is how long the rig's gateway takes to prove its refusals, and gate, if set, what each
	// proof waits for besides.
	slow time.Duration
	gate chan struct{}
}

// rigHooks are a remote rig's server's test hooks, each made from the rig: read runs between reading
// a request and judging its admission, answered once it is judged and answered and the lock let go.
type rigHooks struct {
	read, judged, answered func(*remoteRig) func()
}

// newRemoteRig is a remote rig admitting keys, with public its public addresses.
func newRemoteRig(t *testing.T, keys map[[32]byte]string, public []netip.Addr, hooks *rigHooks) *remoteRig {
	t.Helper()

	cert, identity := testKey(t, x509.ExtKeyUsageServerAuth)

	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert},
		MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true})
	if err != nil {
		t.Fatal(err)
	}

	r := &remoteRig{reg: NewRegistry(), admission: NewAdmission(keys, public), addr: l.Addr().String(),
		identity: identity}

	s := &ControlServer{Registry: r.reg, Identity: identity, Log: slog.New(slog.DiscardHandler), Remote: r.admission,
		// A FILE IT RUNS TO SAY, so a remote node refused it is refused by where it asks from alone.
		Applied: func() ([32]byte, [32]byte) { return sha256.Sum256([]byte("whole")), sha256.Sum256([]byte("rest")) },
		Admit:   func(int) bool { return false },
		Refusals: func(_ context.Context, public []netip.Addr) []Refusal {
			r.mu.Lock()
			r.proved = append(r.proved, public)
			slow, gate := r.slow, r.gate
			r.mu.Unlock()

			time.Sleep(slow)

			if gate != nil {
				<-gate
			}

			out := []Refusal{{What: "loopback", Verdict: RefusalRefused}}
			for _, a := range public {
				out = append(out, Refusal{What: "public " + a.String(), Verdict: RefusalRefused})
			}

			return out
		}}

	r.server = s

	if hooks != nil && hooks.read != nil {
		s.read = hooks.read(r)
	}

	if hooks != nil && hooks.judged != nil {
		s.judged = hooks.judged(r)
	}

	if hooks != nil && hooks.answered != nil {
		s.answered = hooks.answered(r)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- s.ServeTLS(ctx, l) }()

	t.Cleanup(func() {
		cancel()

		if err := <-done; err != nil {
			t.Errorf("ServeTLS: %v", err)
		}
	})

	return r
}

// node is a node's end of r's channel, presenting key and pinning r's identity.
func (r *remoteRig) node(key tls.Certificate) *RemoteControl {
	return &RemoteControl{Address: r.addr, Pin: r.identity, Key: func() (tls.Certificate, error) { return key, nil }}
}

// A REMOTE NODE REGISTERS, READS BACK AND FORGETS ITS SESSIONS UNDER ITS NAME, and learns the
// gateway's identity, which is the key it pins.
func TestARemoteNodeIsHeldUnderItsName(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, nil)
	a := r.node(key)
	ctx := t.Context()

	d := Digest(sha256.Sum256([]byte("session")))
	if err := a.Register(ctx, d, []string{"example.com"}); err != nil {
		t.Fatal(err)
	}

	if held := r.reg.Registered("node:a"); !slices.Equal(held, []Digest{d}) {
		t.Errorf("the registry holds %x under node:a, want the session", held)
	}

	if got, err := a.Registered(ctx); err != nil || !slices.Equal(got, []Digest{d}) {
		t.Errorf("read back %x, %v", got, err)
	}

	if id, err := a.Identity(ctx); err != nil || id != r.identity {
		t.Errorf("identity %x, %v, want %x", id, err, r.identity)
	}

	if err := a.Forget(ctx, d); err != nil || len(r.reg.Registered("node:a")) != 0 {
		t.Errorf("forget: %v, the registry holds %x", err, r.reg.Registered("node:a"))
	}
}

// A GATEWAY WHOSE KEY IS NOT THE ONE A NODE PINS IS REFUSED BY THE NODE, before anything is sent.
func TestANodeRefusesAGatewayWhoseKeyItDoesNotPin(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, nil)

	a := r.node(key)
	a.Pin[0] ^= 0xff

	d := Digest(sha256.Sum256([]byte("session")))
	if err := a.Register(t.Context(), d, nil); !errors.Is(err, ErrNotTheGateway) {
		t.Errorf("a gateway under another key: %v, want ErrNotTheGateway", err)
	}

	if len(r.reg.Registered("node:a")) != 0 {
		t.Error("a node registered with a gateway whose key it does not pin")
	}
}

// A GATEWAY ANSWERING AN IDENTITY OTHER THAN THE KEY IT PRESENTED IS NOT THE GATEWAY.
func TestANodeRefusesAnIdentityOtherThanTheKeyPresented(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	cert, identity := testKey(t, x509.ExtKeyUsageServerAuth)

	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert},
		MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAnyClientCert})
	if err != nil {
		t.Fatal(err)
	}

	s := &ControlServer{Registry: NewRegistry(), Identity: sha256.Sum256([]byte("another key")),
		Log: slog.New(slog.DiscardHandler), Remote: NewAdmission(map[[32]byte]string{digest: "a"}, nil),
		Admit: func(int) bool { return false }}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- s.ServeTLS(ctx, l) }()

	defer func() {
		cancel()
		<-done
	}()

	a := &RemoteControl{Address: l.Addr().String(), Pin: identity,
		Key: func() (tls.Certificate, error) { return key, nil }}

	if _, err := a.Identity(t.Context()); !errors.Is(err, ErrNotTheGateway) {
		t.Errorf("an identity other than its key: %v, want ErrNotTheGateway", err)
	}
}

// A NODE THE GATEWAY'S FILE DOES NOT LIST IS TOLD SO, as its own kind, never an unreachable
// gateway, and registers nothing.
func TestAnUnlistedNodeIsToldItIsNotAdmitted(t *testing.T) {
	t.Parallel()

	_, listed := testKey(t, x509.ExtKeyUsageClientAuth)
	other, _ := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{listed: "a"}, nil, nil)

	d := Digest(sha256.Sum256([]byte("session")))
	if err := r.node(other).Register(t.Context(), d, nil); !errors.Is(err, ErrNotAdmitted) {
		t.Errorf("an unlisted node: %v, want ErrNotAdmitted", err)
	}

	if _, ok := r.reg.sessions[d]; ok {
		t.Error("an unlisted node registered a session")
	}

	// AND A NODE PRESENTING NO KEY AT ALL IS REFUSED AT ITS HANDSHAKE.
	none := &RemoteControl{Address: r.addr, Pin: r.identity, Key: func() (tls.Certificate, error) {
		return tls.Certificate{}, nil
	}}
	if err := none.Register(t.Context(), d, nil); err == nil || errors.Is(err, ErrNotAdmitted) {
		t.Errorf("a node presenting no key: %v, want a refused handshake", err)
	}
}

// TWO NODES OF ONE GATEWAY ARE KEPT APART: neither reads, forgets or takes over the other's session.
func TestTwoRemoteNodesAreKeptApart(t *testing.T) {
	t.Parallel()

	ka, da := testKey(t, x509.ExtKeyUsageClientAuth)
	kb, db := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{da: "a", db: "b"}, nil, nil)
	a, b := r.node(ka), r.node(kb)
	ctx := t.Context()

	d := Digest(sha256.Sum256([]byte("a's session")))
	if err := a.Register(ctx, d, nil); err != nil {
		t.Fatal(err)
	}

	if got, err := b.Registered(ctx); err != nil || len(got) != 0 {
		t.Errorf("b reads back %x, %v, want none of a's", got, err)
	}

	if err := b.Register(ctx, d, nil); !errors.Is(err, ErrRegistrant) {
		t.Errorf("b registering a's session: %v, want ErrRegistrant", err)
	}

	if err := b.Forget(ctx, d); err != nil {
		t.Fatal(err)
	}

	if held := r.reg.Registered("node:a"); !slices.Equal(held, []Digest{d}) {
		t.Errorf("after b's forget, a holds %x, want its session", held)
	}
}

// A RELOAD THAT NO LONGER NAMES A NODE FORGETS EVERY SESSION IT REGISTERED, closing what each held
// open, and refuses its next request; a node it still names keeps its own.
func TestAReloadRevokesANodeItNoLongerNames(t *testing.T) {
	t.Parallel()

	ka, da := testKey(t, x509.ExtKeyUsageClientAuth)
	kb, db := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{da: "a", db: "b"}, nil, nil)
	a, b := r.node(ka), r.node(kb)
	ctx := t.Context()

	sa, sb := Digest(sha256.Sum256([]byte("a"))), Digest(sha256.Sum256([]byte("b")))
	if a.Register(ctx, sa, nil) != nil || b.Register(ctx, sb, nil) != nil {
		t.Fatal("register")
	}

	// A CONNECTION a's session holds open, which its forgetting must close.
	held, peer := net.Pipe()
	defer peer.Close()

	if _, release, err := r.reg.claimDigest(sa, held, func() {}); err != nil {
		t.Fatal(err)
	} else {
		defer release()
	}

	if removed := r.admission.Replace(r.reg, map[[32]byte]string{db: "b"}, nil); !slices.Equal(removed, []string{"a"}) {
		t.Errorf("the reload removed %v, want [a]", removed)
	}

	if got := r.reg.Registered("node:a"); len(got) != 0 {
		t.Errorf("a removed node still holds %x", got)
	}

	// A PIPE WHOSE FAR END IS CLOSED SAYS SO AT ITS DEADLINE, which bounds the read otherwise.
	err := peer.SetReadDeadline(time.Now().Add(10 * time.Second))
	if err == nil {
		_, err = peer.Read(make([]byte, 1))
	}

	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("a removed node's open connection: %v, want it closed", err)
	}

	if err := a.Register(ctx, sa, nil); !errors.Is(err, ErrNotAdmitted) {
		t.Errorf("a removed node's next request: %v, want ErrNotAdmitted", err)
	}

	if got := r.reg.Registered("node:b"); !slices.Equal(got, []Digest{sb}) {
		t.Errorf("a node the reload still names holds %x, want its session", got)
	}
}

// A REQUEST READ BEFORE A RELOAD IS JUDGED BY IT: a node the reload removed while its registration
// was on its way is refused, and holds nothing once the reload has returned, whatever the gateway
// thought of its key as the request arrived.
func TestARequestReadBeforeAReloadIsJudgedByIt(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, &rigHooks{read: func(r *remoteRig) func() {
		return func() {
			if removed := r.admission.Replace(r.reg, nil, nil); !slices.Equal(removed, []string{"a"}) {
				t.Errorf("the reload removed %v, want [a]", removed)
			}
		}
	}})

	d := Digest(sha256.Sum256([]byte("late")))
	if err := r.node(key).Register(t.Context(), d, nil); !errors.Is(err, ErrNotAdmitted) {
		t.Errorf("a registration read before the reload that removed its node: %v, want ErrNotAdmitted", err)
	}

	if got := r.reg.Registered("node:a"); len(got) != 0 {
		t.Errorf("a removed node holds %x, registered by a request read before the reload", got)
	}
}

// A REQUEST IS CARRIED OUT UNDER THE ADMISSION IT WAS JUDGED BY: its registration is in the registry
// while the admission's lock is still held, which a reload's swap cannot take, and a reload that
// removes its node once the lock is let go sweeps it, so nothing it registered outlives the reload.
func TestARegistrationIsMadeUnderTheAdmissionThatJudgedIt(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	d := Digest(sha256.Sum256([]byte("judged")))

	type seen struct {
		held   []Digest
		locked bool
	}

	underLock := make(chan seen, 1)

	var once sync.Once

	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, &rigHooks{
		judged: func(r *remoteRig) func() {
			return func() {
				// THE LOCK HELD: a writer cannot take it.
				locked := !r.admission.mu.TryLock()
				if !locked {
					r.admission.mu.Unlock()
				}

				underLock <- seen{held: r.reg.Registered("node:a"), locked: locked}
			}
		},
		answered: func(r *remoteRig) func() {
			return func() {
				once.Do(func() {
					if removed := r.admission.Replace(r.reg, nil, nil); !slices.Equal(removed, []string{"a"}) {
						t.Errorf("the reload removed %v, want [a]", removed)
					}
				})
			}
		},
	})

	if err := r.node(key).Register(t.Context(), d, nil); err != nil {
		t.Fatalf("a registration admitted before the reload: %v", err)
	}

	got := <-underLock
	if !got.locked || !slices.Equal(got.held, []Digest{d}) {
		t.Errorf("with its judgement's lock held (%v) the registry held %x, want the registration made under it",
			got.locked, got.held)
	}

	if held := r.reg.Registered("node:a"); len(held) != 0 {
		t.Errorf("a removed node holds %x, registered outside the admission that judged it", held)
	}
}

// A PEER WHOSE KEY IS NOT LISTED HAS A SECOND TO ASK: one that sends nothing is answered not admitted
// once its second is up, never held the ten seconds an admitted request has.
func TestAnUnlistedPeerIsAnsweredWithinASecond(t *testing.T) {
	t.Parallel()

	_, listed := testKey(t, x509.ExtKeyUsageClientAuth)
	other, _ := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{listed: "a"}, nil, nil)

	dialer := &tls.Dialer{Config: &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{other},
		InsecureSkipVerify: true, VerifyConnection: pinned(r.identity)}}

	// TIMED FROM BEFORE THE DIAL, so the gateway's second, begun when its handshake is done, is never
	// measured short.
	begun := time.Now()

	conn, err := dialer.DialContext(t.Context(), "tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if err := conn.SetDeadline(begun.Add(controlWait)); err != nil {
		t.Fatal(err)
	}

	// SILENT: nothing is written, and the gateway answers once its wait for the request is up.
	ans, err := readControlWithin[controlAnswer](conn, maxAnswer)
	waited := time.Since(begun)

	if err != nil || ans.Error != controlRefusedPeer {
		t.Errorf("a silent unlisted peer was answered %+v, %v, want not admitted", ans, err)
	}

	if waited < unlistedWait || waited >= 3*unlistedWait {
		t.Errorf("a silent unlisted peer was answered after %v, want about %v", waited, unlistedWait)
	}
}

// A PEER LISTED AFTER THE PEEK THAT DID NOT LIST IT HAS AN ADMITTED REQUEST'S BOUND: a reload
// between the two admits it, and its answer, taking longer than an unlisted peer's second, reaches it.
func TestAPeerListedAfterItsPeekHasTheAdmittedBound(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)

	var once sync.Once

	r := newRemoteRig(t, map[[32]byte]string{}, nil, &rigHooks{read: func(r *remoteRig) func() {
		return func() {
			once.Do(func() { r.admission.Replace(r.reg, map[[32]byte]string{digest: "a"}, nil) })
		}
	}})

	r.mu.Lock()
	r.slow = 2 * unlistedWait
	r.mu.Unlock()

	if _, err := r.node(key).Refusals(t.Context()); err != nil {
		t.Errorf("a refusals proof longer than an unlisted peer's bound, for a peer listed after its peek: %v", err)
	}
}

// AN ADMITTED NODE IS NOT HELD TO ITS ADDRESS'S SHARE: it opens a connection a request and starts its
// sessions together, so more than the share at once are all answered.
func TestAnAdmittedNodeIsNotHeldToItsAddressesShare(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, nil)

	dialer := &tls.Dialer{Config: &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{key},
		InsecureSkipVerify: true, VerifyConnection: pinned(r.identity)}}

	// THE SHARE HELD BY ADMITTED CONNECTIONS, each past its handshake and waiting to send.
	for range maxRemoteConnsFrom {
		c, err := dialer.DialContext(t.Context(), "tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = c.Close() })
	}

	// ASKED AGAIN WITHIN 3 S, far inside the 10 s the held connections wait: the last of them may not
	// yet have given its share back as its dial returns.
	deadline := time.Now().Add(3 * time.Second)

	for {
		_, err := r.node(key).Registered(t.Context())
		if err == nil {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("an admitted node past its address's share: %v, want answered", err)
		}

		time.Sleep(20 * time.Millisecond)
	}
}

// A NODE STARTING MANY SESSIONS AT ONCE IS NEVER REFUSED BY ITS OWN GATEWAY: its requests wait their
// turn under its address's share, and every one is answered.
func TestANodesBurstOfRequestsIsAllAnswered(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, nil)
	node := r.node(key)

	const burst = 4 * maxRemoteConnsFrom

	errs := make(chan error, burst)

	var wg sync.WaitGroup

	for i := range burst {
		wg.Go(func() { errs <- node.Register(t.Context(), Digest(sha256.Sum256([]byte{byte(i)})), nil) })
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Errorf("a request of a node's burst: %v, want answered", err)
		}
	}

	if got := r.reg.Registered("node:a"); len(got) != burst {
		t.Errorf("the burst registered %d sessions, want %d", len(got), burst)
	}
}

// A NODE HAS remoteAtOnce TURNS, and one more request waits for a turn, ending with its context:
// held at the key each turn reads, the requests that took them hold every one.
func TestANodesRequestsWaitForTheirTurns(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, nil)

	held := make(chan struct{})
	reached := make(chan struct{}, remoteAtOnce)

	var calls sync.Mutex

	n := 0
	node := &RemoteControl{Address: r.addr, Pin: r.identity, Key: func() (tls.Certificate, error) {
		calls.Lock()
		n++
		hold := n <= remoteAtOnce
		calls.Unlock()

		if hold {
			reached <- struct{}{}
			<-held
		}

		return key, nil
	}}

	done := make(chan error, remoteAtOnce)

	for range remoteAtOnce {
		go func() {
			_, err := node.Registered(t.Context())
			done <- err
		}()
	}

	for range remoteAtOnce {
		<-reached
	}

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	if _, err := node.Registered(ctx); err == nil || !strings.Contains(err.Error(), "waiting for a turn") {
		t.Errorf("a request past the node's turns: %v, want it waiting for a turn until its context ended", err)
	}

	close(held)

	for range remoteAtOnce {
		if err := <-done; err != nil {
			t.Errorf("a request holding a turn: %v", err)
		}
	}
}

// A SLOW ANSWER HOLDS NO TURN: a node's turns are given back once each handshake is done, so its
// requests waiting on the gateway's answers never hold up its next one.
func TestASlowAnswerHoldsNoTurn(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, nil)

	r.mu.Lock()
	r.slow = 2 * time.Second
	r.mu.Unlock()

	node := r.node(key)
	done := make(chan error, remoteAtOnce)

	for range remoteAtOnce {
		go func() {
			_, err := node.Refusals(t.Context())
			done <- err
		}()
	}

	// THE SLOW ONES UNDER WAY at the gateway, each past its handshake.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		r.mu.Lock()
		under := len(r.proved)
		r.mu.Unlock()

		if under == remoteAtOnce {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("%d of the slow requests reached the gateway", under)
		}
	}

	begun := time.Now()

	if _, err := node.Registered(t.Context()); err != nil {
		t.Fatal(err)
	}

	if waited := time.Since(begun); waited >= time.Second {
		t.Errorf("a request beside slow answers waited %v, want none of their two seconds", waited)
	}

	for range remoteAtOnce {
		if err := <-done; err != nil {
			t.Errorf("a slow answer: %v", err)
		}
	}
}

// A REQUEST WHOSE CONTEXT IS CANCELLED STOPS WAITING FOR ITS ANSWER, its connection closed, not held
// to the channel's ten seconds: a cancel, unlike a deadline, is no deadline the connection carries.
func TestARequestEndsWithItsContext(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, nil)

	r.mu.Lock()
	r.slow = 3 * time.Second
	r.mu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// CANCELLED ONCE THE REQUEST IS AT THE GATEWAY, past its dial, waiting on its answer.
	go func() {
		for ctx.Err() == nil {
			r.mu.Lock()
			under := len(r.proved)
			r.mu.Unlock()

			if under == 1 {
				cancel()

				return
			}

			time.Sleep(10 * time.Millisecond)
		}
	}()

	begun := time.Now()

	_, err := r.node(key).Refusals(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("a request cancelled at the gateway: %v, want its cancel said", err)
	}

	if waited := time.Since(begun); waited >= 2*time.Second {
		t.Errorf("a request cancelled at the gateway waited %v", waited)
	}
}

// heldRequests runs n of fn at once against a rig whose refusals wait at its gate, collecting each
// result once; release opens the gate, and results waits for every one, joined on every way out.
type heldRequests struct {
	gate    chan struct{}
	once    sync.Once
	wg      sync.WaitGroup
	mu      sync.Mutex
	results []error
}

func holdRequests(t *testing.T, r *remoteRig) *heldRequests {
	t.Helper()

	h := &heldRequests{gate: make(chan struct{})}

	r.mu.Lock()
	r.gate = h.gate
	r.mu.Unlock()

	t.Cleanup(func() {
		h.release()
		h.wg.Wait()
	})

	return h
}

func (h *heldRequests) run(n int, fn func() error) {
	for range n {
		h.wg.Go(func() {
			err := fn()

			h.mu.Lock()
			h.results = append(h.results, err)
			h.mu.Unlock()
		})
	}
}

func (h *heldRequests) release() { h.once.Do(func() { close(h.gate) }) }

// all releases the gate and answers every result, once each has come.
func (h *heldRequests) all() []error {
	h.release()
	h.wg.Wait()

	h.mu.Lock()
	defer h.mu.Unlock()

	return slices.Clone(h.results)
}

// proved is how many refusals proofs the rig's gateway has begun.
func (r *remoteRig) provedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return len(r.proved)
}

// waitFor waits for cond within ten seconds, failing with what.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()

	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not hold within 10 s", what)
		}
	}
}

// ONE NODE'S FLOOD LEAVES ROOM FOR ANOTHER: a node holds exactly remoteOpen of its requests at its
// gateway, the rest waiting at the node, and a second node is answered while the first's are held.
func TestOneNodesFloodLeavesRoomForAnother(t *testing.T) {
	t.Parallel()

	ka, da := testKey(t, x509.ExtKeyUsageClientAuth)
	kb, db := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{da: "a", db: "b"}, nil, nil)
	h := holdRequests(t, r)
	flood := r.node(ka)

	const sent = remoteOpen + 8

	h.run(sent, func() error {
		_, err := flood.Refusals(t.Context())

		return err
	})

	waitFor(t, "the flood's open requests reaching the gateway", func() bool { return r.provedCount() >= remoteOpen })

	// THE REST WAIT AT THE NODE: none past remoteOpen reaches the gateway while they are held.
	time.Sleep(300 * time.Millisecond)

	if got := r.provedCount(); got != remoteOpen {
		t.Errorf("%d of a node's requests are open at its gateway, want %d", got, remoteOpen)
	}

	if _, err := r.node(kb).Registered(t.Context()); err != nil {
		t.Errorf("a second node beside the first's flood: %v, want answered", err)
	}

	for _, err := range h.all() {
		if err != nil {
			t.Errorf("a request of the flood: %v", err)
		}
	}

	if got := r.provedCount(); got != sent {
		t.Errorf("the gateway began %d of the flood's proofs, want all %d once released", got, sent)
	}
}

// A PROBE NEVER WAITS FOR ANOTHER REQUEST'S ANSWER: with every open place a node has held, a probe,
// whose deadline is its session's start's, is still asked and answered within its own bound.
func TestAProbeTakesNoOpenPlace(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, nil)
	h := holdRequests(t, r)
	node := r.node(key)

	h.run(remoteOpen, func() error {
		_, err := node.Refusals(t.Context())

		return err
	})

	waitFor(t, "the node's open places held", func() bool { return r.provedCount() == remoteOpen })

	// THE RIG'S GATEWAY NAMES NO EDGE, so the probe is answered at once that it presents none.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	err := node.Probe(ctx, "https://edge.example/browser/egress-probe", egressprobe.NewSecret("probe"))
	if !errors.Is(err, ErrControl) || !strings.Contains(err.Error(), "names another edge, or none") {
		t.Errorf("a probe beside a node's held requests: %v, want the gateway's answer that it names no edge", err)
	}

	// THE HELD REQUESTS STILL HELD as the probe was answered, and each answered once released.
	if got := r.provedCount(); got != remoteOpen {
		t.Errorf("%d proofs begun as the probe was answered, want the %d held", got, remoteOpen)
	}

	for _, err := range h.all() {
		if err != nil {
			t.Errorf("a held request: %v", err)
		}
	}
}

// AN ADMITTED NODE IS HELD TO ITS SHARE OF THE GATEWAY'S SLOTS whatever its client does: a request of
// one node past maxRemoteConnsPerNode is refused, a registration among them registering nothing,
// another node is answered all the while, and the node has its whole share again once they end.
func TestAnAdmittedNodeIsHeldToItsShareOfTheGateway(t *testing.T) {
	t.Parallel()

	ka, da := testKey(t, x509.ExtKeyUsageClientAuth)
	kb, db := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{da: "a", db: "b"}, nil, nil)
	h := holdRequests(t, r)

	// CLIENTS OF ONE KEY, each with places of its own, holding the node's share between them.
	for range maxRemoteConnsPerNode / remoteOpen {
		c := r.node(ka)

		h.run(remoteOpen, func() error {
			_, err := c.Refusals(t.Context())

			return err
		})
	}

	waitFor(t, "the node's share held", func() bool { return r.provedCount() == maxRemoteConnsPerNode })

	d := Digest(sha256.Sum256([]byte("past the share")))

	err := r.node(ka).Register(t.Context(), d, nil)
	if !errors.Is(err, ErrControl) || !strings.Contains(err.Error(), "as many of this node's") {
		t.Errorf("a registration past the node's share: %v, want refused as busy", err)
	}

	if got := r.reg.Registered("node:a"); len(got) != 0 {
		t.Errorf("a registration refused as busy registered %x", got)
	}

	if _, err := r.node(kb).Registered(t.Context()); err != nil {
		t.Errorf("another node beside one holding its share: %v, want answered", err)
	}

	for _, err := range h.all() {
		if err != nil {
			t.Errorf("a request holding the node's share: %v", err)
		}
	}

	// ITS WHOLE SHARE AGAIN, every held request ended.
	waitFor(t, "the node's share given back", func() bool {
		r.server.openMu.Lock()
		defer r.server.openMu.Unlock()

		return r.server.openBy["a"] == 0
	})

	if err := r.node(ka).Register(t.Context(), d, nil); err != nil {
		t.Errorf("a registration once the node's share was given back: %v", err)
	}
}

// A NODE'S SILENT CONNECTIONS COUNT AGAINST ITS SHARE from its handshake: a key holding its share of
// the gateway with connections that send nothing is answered busy past it, and another node is
// answered all the while.
func TestANodesSilentConnectionsCountAgainstItsShare(t *testing.T) {
	t.Parallel()

	ka, da := testKey(t, x509.ExtKeyUsageClientAuth)
	kb, db := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{da: "a", db: "b"}, nil, nil)

	dialer := &tls.Dialer{Config: &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{ka},
		InsecureSkipVerify: true, VerifyConnection: pinned(r.identity)}}

	held := func() int {
		r.server.openMu.Lock()
		defer r.server.openMu.Unlock()

		return r.server.openBy["a"]
	}

	// EACH COUNTED BEFORE THE NEXT IS DIALLED, so the address's share, given back as each is admitted,
	// is never crowded by the test's own dials.
	for i := range maxRemoteConnsPerNode {
		c, err := dialer.DialContext(t.Context(), "tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = c.Close() })

		waitFor(t, "a silent connection counted against its node", func() bool { return held() == i+1 })
	}

	if _, err := r.node(ka).Registered(t.Context()); err == nil || !strings.Contains(err.Error(), "as many of this node's") {
		t.Errorf("a request of a node holding its share silently: %v, want refused as busy", err)
	}

	if _, err := r.node(kb).Registered(t.Context()); err != nil {
		t.Errorf("another node beside one holding its share silently: %v, want answered", err)
	}
}

// A NODE PAST ITS SHARE IS ANSWERED BUSY, a silent one too, and one a reload removed since its peek is
// answered not admitted: the busy answer is written within a bound of its own, and only to a node
// still admitted.
func TestABusyNodeIsAnsweredBusyOrNotAdmitted(t *testing.T) {
	t.Parallel()

	ka, da := testKey(t, x509.ExtKeyUsageClientAuth)

	var (
		mu     sync.Mutex
		remove bool
	)

	r := newRemoteRig(t, map[[32]byte]string{da: "a"}, nil, &rigHooks{read: func(r *remoteRig) func() {
		return func() {
			mu.Lock()
			defer mu.Unlock()

			if remove {
				r.admission.Replace(r.reg, nil, nil)
			}
		}
	}})

	dialer := &tls.Dialer{Config: &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{ka},
		InsecureSkipVerify: true, VerifyConnection: pinned(r.identity)}}

	held := func() int {
		r.server.openMu.Lock()
		defer r.server.openMu.Unlock()

		return r.server.openBy["a"]
	}

	for i := range maxRemoteConnsPerNode {
		c, err := dialer.DialContext(t.Context(), "tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = c.Close() })

		waitFor(t, "a silent connection counted against its node", func() bool { return held() == i+1 })
	}

	if got := held(); got != maxRemoteConnsPerNode {
		t.Fatalf("%d of the node's silent connections still counted as the next was dialled, want %d", got,
			maxRemoteConnsPerNode)
	}

	// SILENT PAST ITS READ'S SECOND, still answered busy, within that second and its own write's.
	begun := time.Now()

	c, err := dialer.DialContext(t.Context(), "tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}

	defer c.Close()

	if err := c.SetDeadline(time.Now().Add(controlWait)); err != nil {
		t.Fatal(err)
	}

	if ans, err := readControlWithin[controlAnswer](c, maxAnswer); err != nil || ans.Error != controlRefusedBusy {
		t.Errorf("a silent node past its share was answered %+v, %v, want busy", ans, err)
	}

	if waited := time.Since(begun); waited < unlistedWait-100*time.Millisecond || waited >= unlistedWait+2*time.Second {
		t.Errorf("a silent node past its share was answered after %v, want once its read's %v passed", waited,
			unlistedWait)
	}

	// REMOVED SINCE ITS PEEK: not admitted, never busy.
	mu.Lock()
	remove = true
	mu.Unlock()

	if _, err := r.node(ka).Registered(t.Context()); !errors.Is(err, ErrNotAdmitted) {
		t.Errorf("a node past its share that a reload removed since its peek: %v, want ErrNotAdmitted", err)
	}
}

// A GATEWAY THAT IS NOT THE ONE PINNED IS DIALLED ONCE: a refusal of its key is never asked again.
func TestAWrongGatewayIsDialledOnce(t *testing.T) {
	t.Parallel()

	key, _ := testKey(t, x509.ExtKeyUsageClientAuth)
	cert, _ := testKey(t, x509.ExtKeyUsageServerAuth)

	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert},
		MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAnyClientCert})
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu      sync.Mutex
		accepts int
	)

	served := make(chan struct{})

	go func() {
		defer close(served)

		for {
			c, err := l.Accept()
			if err != nil {
				return
			}

			mu.Lock()
			accepts++
			mu.Unlock()

			_ = c.(*tls.Conn).HandshakeContext(t.Context()) //nolint:errcheck // the node's refusal ends it
			_ = c.Close()
		}
	}()

	defer func() {
		_ = l.Close()
		<-served
	}()

	node := &RemoteControl{Address: l.Addr().String(), Pin: [32]byte{1},
		Key: func() (tls.Certificate, error) { return key, nil }}

	if _, err := node.Registered(t.Context()); !errors.Is(err, ErrNotTheGateway) {
		t.Fatalf("a gateway under another key: %v, want ErrNotTheGateway", err)
	}

	mu.Lock()
	defer mu.Unlock()

	if accepts != 1 {
		t.Errorf("a gateway under another key was dialled %d times, want once", accepts)
	}
}

// A REQUEST WHOSE KEY CANNOT BE READ GIVES ITS TURN BACK: a node whose key is missing asks again,
// and once it can be read, is answered, however many requests failed before it.
func TestAFailedKeyGivesItsTurnBack(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, nil)

	var (
		mu      sync.Mutex
		missing = true
	)

	node := &RemoteControl{Address: r.addr, Pin: r.identity, Key: func() (tls.Certificate, error) {
		mu.Lock()
		defer mu.Unlock()

		if missing {
			return tls.Certificate{}, errors.New("no key yet")
		}

		return key, nil
	}}

	for range 2 * remoteOpen {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		_, err := node.Registered(ctx)

		cancel()

		if err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a request with no key: %v, want refused at once, never waiting for a place", err)
		}
	}

	mu.Lock()
	missing = false
	mu.Unlock()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	if _, err := node.Registered(ctx); err != nil {
		t.Errorf("a request once the key can be read: %v, want answered", err)
	}
}

// firstClosed is a listener whose first connection is closed unread, as a gateway whose address's
// share is full for the moment closes one, counting what it accepts.
type firstClosed struct {
	net.Listener

	mu       sync.Mutex
	accepted int
}

func (l *firstClosed) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}

		l.mu.Lock()
		l.accepted++
		first := l.accepted == 1
		l.mu.Unlock()

		if !first {
			return c, nil
		}

		_ = c.Close()
	}
}

// A DIAL ITS GATEWAY CLOSED UNREAD IS ASKED AGAIN: a node turned away before its handshake asks once
// more and is answered.
func TestADialClosedUnreadIsAskedAgain(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	cert, identity := testKey(t, x509.ExtKeyUsageServerAuth)

	raw, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	counted := &firstClosed{Listener: raw}
	l := tls.NewListener(counted, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true})

	s := &ControlServer{Registry: NewRegistry(), Identity: identity, Log: slog.New(slog.DiscardHandler),
		Admit: func(int) bool { return false }, Remote: NewAdmission(map[[32]byte]string{digest: "a"}, nil)}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- s.ServeTLS(ctx, l) }()

	defer func() {
		cancel()
		<-done
	}()

	node := &RemoteControl{Address: raw.Addr().String(), Pin: identity,
		Key: func() (tls.Certificate, error) { return key, nil }}

	if _, err := node.Registered(t.Context()); err != nil {
		t.Errorf("a node whose first dial was closed unread: %v, want answered", err)
	}

	counted.mu.Lock()
	defer counted.mu.Unlock()

	if counted.accepted != 2 {
		t.Errorf("the gateway accepted %d dials, want the one closed unread and the one asked again", counted.accepted)
	}
}

// A REDIAL CUT SHORT BY ITS CONTEXT SAYS SO: a node whose gateway refuses its dials, cancelled while
// it waits to dial again, answers its cancel, not the dial before it.
func TestARedialCutShortSaysItsCancel(t *testing.T) {
	t.Parallel()

	key, _ := testKey(t, x509.ExtKeyUsageClientAuth)

	// AN ADDRESS NOTHING LISTENS ON: every dial is refused at once.
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := l.Addr().String()
	_ = l.Close()

	node := &RemoteControl{Address: addr, Key: func() (tls.Certificate, error) { return key, nil }}

	ctx, cancel := context.WithCancel(t.Context())
	stop := time.AfterFunc(2*remoteRedialFirst, cancel)

	defer stop.Stop()

	if _, err := node.Registered(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("a redial cut short: %v, want its cancel", err)
	}
}

// NO ONE ADDRESS TAKES EVERY SLOT: connections that never finish a handshake hold at most their
// address's share, beyond which the next is closed unread, and their ending frees it.
func TestNoOneAddressHoldsEverySlot(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, nil)

	opened := time.Now()

	var idle []net.Conn

	for range maxRemoteConnsFrom {
		c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}

		idle = append(idle, c)
	}

	if _, err := r.node(key).Registered(t.Context()); err == nil {
		t.Error("a connection past its address's share was answered")
	}

	for _, c := range idle {
		_ = c.Close()
	}

	// FREED BY THEIR CLOSE, never by the handshakes' own bound, which would free them anyway: answered
	// before that bound passes from when they were opened.
	if _, err := r.node(key).Registered(t.Context()); err != nil {
		t.Fatalf("once its idle connections ended: %v", err)
	}

	if waited := time.Since(opened); waited >= handshakeWait {
		t.Errorf("the share was given back %v after its idle connections were opened, no sooner than their own bound", waited)
	}
}

// A REMOTE NODE'S REFUSALS ARE PROVED AGAINST THE PUBLIC ADDRESSES THE GATEWAY'S OWN FILE NAMES, and
// a remote request naming addresses of its own is refused, since it cannot know them.
func TestARemoteNodesRefusalsAreTheGatewaysOwnAddresses(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	public := []netip.Addr{netip.MustParseAddr("203.0.113.7")}
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, public, nil)
	a := r.node(key)

	got, err := a.Refusals(t.Context())
	if err != nil || len(got) != 2 || got[1].What != "public 203.0.113.7" {
		t.Errorf("refusals %+v, %v, want the configured public address proved", got, err)
	}

	if _, err := askRefusals(t.Context(), a.ask, controlRequest{Op: opRefusals,
		Addresses: []string{"198.51.100.1"}}); !errors.Is(err, ErrControl) {
		t.Errorf("a remote request naming addresses: %v, want ErrControl", err)
	}

	// A RELOAD'S PUBLIC ADDRESSES ARE THE NEXT REQUEST'S.
	next := []netip.Addr{netip.MustParseAddr("198.51.100.9")}
	r.admission.Replace(r.reg, map[[32]byte]string{digest: "a"}, next)

	if _, err := a.Refusals(t.Context()); err != nil {
		t.Fatal(err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.proved) != 2 || !slices.Equal(r.proved[0], public) || !slices.Equal(r.proved[1], next) {
		t.Errorf("the gateway proved against %v, want %v then %v", r.proved, public, next)
	}
}

// A CONTROL MESSAGE IS ONE JSON OBJECT: a null, which would decode to a zero answer read as success,
// and any other value are refused, and the decoder's own words, which can carry the peer's, are never
// quoted.
func TestAControlMessageIsOneObject(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{"null\n", "[]\n", "\"ok\"\n", "1\n", " null\n"} {
		if _, err := readControlWithin[controlAnswer](strings.NewReader(raw), maxAnswer); !errors.Is(err, ErrControl) {
			t.Errorf("%q: %v, want refused", raw, err)
		}
	}

	if ans, err := readControlWithin[controlAnswer](strings.NewReader("{}\n"), maxAnswer); err != nil || ans.Error != "" {
		t.Errorf("an empty object: %+v, %v, want success", ans, err)
	}

	for _, raw := range []string{`{"secret-from-the-peer": 1}`, `{"error": "secret-from-the-peer", "x": 1}`,
		`{"error": ["secret-from-the-peer"]}`} {
		_, err := readControlWithin[controlAnswer](strings.NewReader(raw+"\n"), maxAnswer)
		if !errors.Is(err, ErrControl) || strings.Contains(err.Error(), "secret-from-the-peer") {
			t.Errorf("%s: %v, want refused quoting nothing of it", raw, err)
		}
	}

	for _, raw := range []string{"\n", " \n", "\ufeff{}\n"} {
		if _, err := readControlWithin[controlAnswer](strings.NewReader(raw), maxAnswer); !errors.Is(err, ErrControl) {
			t.Errorf("%q: %v, want refused", raw, err)
		}
	}

	if _, err := readControlWithin[controlAnswer](strings.NewReader(" \t{}\n"), maxAnswer); err != nil {
		t.Errorf("an object after spaces: %v", err)
	}
}

// fakeRemote is a connection whose peer is addr.
type fakeRemote struct {
	net.Conn
	addr net.Addr
}

func (f fakeRemote) RemoteAddr() net.Addr { return f.addr }

// A PEER IS COUNTED BY ITS OWN ADDRESS: two addresses of one IPv6 /64, as a cloud subnet's nodes hold,
// are two shares, and an IPv4-mapped one is its IPv4 address's.
func TestAPeerIsCountedByItsOwnAddress(t *testing.T) {
	t.Parallel()

	at := func(s string) netip.Addr {
		return remoteSource(fakeRemote{addr: net.TCPAddrFromAddrPort(netip.MustParseAddrPort(s))})
	}

	if a, b := at("[2001:db8:1:2::10]:1"), at("[2001:db8:1:2::11]:1"); a == b {
		t.Errorf("two addresses of one /64 counted as one: %v", a)
	}

	if a, b := at("[::ffff:10.0.0.1]:1"), at("10.0.0.1:2"); a != b {
		t.Errorf("an IPv4-mapped address counted apart from its IPv4 address: %v, %v", a, b)
	}
}

// closeHeld is a connection whose Close says it began and waits to be let go.
type closeHeld struct {
	net.Conn
	began, release chan struct{}
}

func (c *closeHeld) Close() error {
	close(c.began)
	<-c.release

	return c.Conn.Close()
}

// closingRig is a registry holding one session of d as node:a's, with one connection whose close
// waits to be let go, in a synctest bubble.
func closingRig(t *testing.T, d Digest) (*Registry, *closeHeld) {
	t.Helper()

	reg := NewRegistry()

	if err := reg.Register("node:a", d, Rule{}); err != nil {
		t.Fatal(err)
	}

	a, b := net.Pipe()
	t.Cleanup(func() { _ = b.Close() })

	held := &closeHeld{Conn: a, began: make(chan struct{}), release: make(chan struct{})}

	_, release, err := reg.claimDigest(d, held, func() {})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(release)

	return reg, held
}

// forgetting starts node:a's forget of d, answering a channel closed once it answers.
func forgetting(reg *Registry, d Digest) chan struct{} {
	done := make(chan struct{})

	go func() {
		defer close(done)
		reg.Forget("node:a", d)
	}()

	return done
}

func answered(done chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// A FORGET JOINS ONE UNDER WAY: a second forget of a session whose first is still closing its
// connections answers only once they are closed, never at once that nothing is held.
func TestAForgetJoinsOneUnderWay(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		d := Digest(sha256.Sum256([]byte("closing")))
		reg, held := closingRig(t, d)

		first := forgetting(reg, d)
		<-held.began

		// BOTH BLOCKED: the first in its close, the second wherever it waits.
		second := forgetting(reg, d)
		synctest.Wait()

		if answered(second) {
			t.Error("a second forget answered while the first was still closing the session's connections")
		}

		close(held.release)
		synctest.Wait()

		if !answered(first) || !answered(second) {
			t.Error("a forget did not answer once the connections were closed")
		}
	})
}

// A FORGET WAITS FOR AN EARLIER FORGET OF THE SAME DIGEST: a session registered again while the first
// forget is still closing the earlier session's connections is forgotten, and that forget answers only
// once the earlier session's are closed too; both ended, the session is gone and its digest free.
func TestAForgetWaitsForAnEarlierOneOfTheSameDigest(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		d := Digest(sha256.Sum256([]byte("again")))
		reg, held := closingRig(t, d)

		first := forgetting(reg, d)
		<-held.began

		// REGISTERED AGAIN between the two forgets.
		if err := reg.Register("node:a", d, Rule{}); err != nil {
			close(held.release)
			t.Fatal(err)
		}

		second := forgetting(reg, d)
		synctest.Wait()

		if answered(second) {
			t.Error("a forget answered while an earlier forget of its digest was still closing its connections")
		}

		close(held.release)
		synctest.Wait()

		if !answered(first) || !answered(second) {
			t.Fatal("a forget did not answer once the connections were closed")
		}

		if got := reg.Registered("node:a"); len(got) != 0 {
			t.Errorf("the session registered between two forgets is still held: %x", got)
		}

		if err := reg.Register("node:b", d, Rule{}); err != nil {
			t.Errorf("a digest whose two forgets ended is refused to another registrant: %v", err)
		}
	})
}

// A DIGEST ANOTHER REGISTRANT'S FORGET IS STILL CLOSING IS REFUSED TO ANOTHER: no node takes a session
// whose connections another's forget has not yet ended; once closed, it is free.
func TestADigestClosingIsRefusedToAnother(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		d := Digest(sha256.Sum256([]byte("another")))
		reg, held := closingRig(t, d)

		first := forgetting(reg, d)
		<-held.began

		if err := reg.Register("node:b", d, Rule{}); !errors.Is(err, ErrRegistrant) {
			t.Errorf("another registrant registered a digest still closing: %v, want ErrRegistrant", err)
		}

		close(held.release)
		synctest.Wait()

		if !answered(first) {
			t.Fatal("the forget did not answer once its connection was closed")
		}

		if err := reg.Register("node:b", d, Rule{}); err != nil {
			t.Errorf("a digest closed is refused to another registrant: %v", err)
		}
	})
}
