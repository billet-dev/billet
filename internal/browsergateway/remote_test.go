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
	"sync"
	"testing"
	"time"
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
	addr      string
	identity  [32]byte

	mu     sync.Mutex
	proved [][]netip.Addr
}

// newRemoteRig is a remote rig admitting keys, with public its public addresses; read, if any, is
// the hook its server runs between reading a request and judging its admission.
func newRemoteRig(t *testing.T, keys map[[32]byte]string, public []netip.Addr,
	read func(*remoteRig) func(),
) *remoteRig {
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
		Admit: func(int) bool { return false },
		Refusals: func(_ context.Context, public []netip.Addr) []Refusal {
			r.mu.Lock()
			r.proved = append(r.proved, public)
			r.mu.Unlock()

			out := []Refusal{{What: "loopback", Verdict: RefusalRefused}}
			for _, a := range public {
				out = append(out, Refusal{What: "public " + a.String(), Verdict: RefusalRefused})
			}

			return out
		}}

	if read != nil {
		s.read = read(r)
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

	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("a removed node's open connection read %v, want it closed", err)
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
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, func(r *remoteRig) func() {
		return func() {
			if removed := r.admission.Replace(r.reg, nil, nil); !slices.Equal(removed, []string{"a"}) {
				t.Errorf("the reload removed %v, want [a]", removed)
			}
		}
	})

	d := Digest(sha256.Sum256([]byte("late")))
	if err := r.node(key).Register(t.Context(), d, nil); !errors.Is(err, ErrNotAdmitted) {
		t.Errorf("a registration read before the reload that removed its node: %v, want ErrNotAdmitted", err)
	}

	if got := r.reg.Registered("node:a"); len(got) != 0 {
		t.Errorf("a removed node holds %x, registered by a request read before the reload", got)
	}
}

// NO ONE ADDRESS TAKES EVERY SLOT: connections that never finish a handshake hold at most their
// address's share, beyond which the next is closed unread, and their ending frees it.
func TestNoOneAddressHoldsEverySlot(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, nil)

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

	deadline := time.Now().Add(10 * time.Second)

	for {
		if _, err := r.node(key).Registered(t.Context()); err == nil {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("the address's share was not freed once its idle connections ended")
		}

		time.Sleep(20 * time.Millisecond)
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
