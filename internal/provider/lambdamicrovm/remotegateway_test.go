package lambdamicrovm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"log/slog"
	"math/big"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/provider"
)

func remoteTestKey(t *testing.T, usage x509.ExtKeyUsage) (tls.Certificate, [32]byte) {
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

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, browsergateway.KeyDigest(cert)
}

// remoteTestGateway is a gateway's remote control channel at addr, under cert, admitting node's key
// as "node-a", until the answered stop, answering its registry, address and admission.
func remoteTestGateway(t *testing.T, addr string, cert tls.Certificate, identity, node [32]byte) (
	*browsergateway.Registry, string, func(), *browsergateway.Admission,
) {
	t.Helper()

	l, err := tls.Listen("tcp", addr, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true})
	if err != nil {
		t.Fatal(err)
	}

	reg := browsergateway.NewRegistry()
	admission := browsergateway.NewAdmission(map[[32]byte]string{node: "node-a"}, nil)
	s := &browsergateway.ControlServer{Registry: reg, Identity: identity, Log: slog.New(slog.DiscardHandler),
		Admit: func(int) bool { return false }, Remote: admission}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		_ = s.ServeTLS(ctx, l) //nolint:errcheck // what it serves is the test's to judge
	}()

	stop := func() {
		cancel()
		<-done
	}

	t.Cleanup(stop)

	return reg, l.Addr().String(), stop, admission
}

// THE KEEPER REGISTERS AGAIN WHAT A RESTARTED GATEWAY ON ANOTHER HOST LOST (#2200): the provider
// reaches its gateway over the remote channel as it reaches a local one, its session registered
// under the node's name, and once the gateway restarts holding nothing, the keeper registers it
// again with its list.
func TestTheKeeperRegistersAgainThroughARemoteGateway(t *testing.T) {
	t.Parallel()

	cert, identity := remoteTestKey(t, x509.ExtKeyUsageServerAuth)
	key, node := remoteTestKey(t, x509.ExtKeyUsageClientAuth)

	reg, addr, stop, _ := remoteTestGateway(t, "127.0.0.1:0", cert, identity, node)

	gw := &browsergateway.RemoteControl{Address: addr, Pin: identity,
		Key: func() (tls.Certificate, error) { return key, nil }}
	r := newRigGateway(t, gw)
	spec := browserSpec(t, "billet-ws-remote", []string{"example.com"})

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	d := mustDigest(t, mustRecord(t, r.p, spec.Name))
	if got := reg.Registered("node:node-a"); !slices.Equal(got, []browsergateway.Digest{d}) {
		t.Fatalf("the remote gateway holds %x under node:node-a, want the session", got)
	}

	// THE GATEWAY RESTARTS AT ITS ADDRESS, ITS KEY ITS OWN, HOLDING NOTHING.
	stop()

	reg, _, _, _ = remoteTestGateway(t, addr, cert, identity, node)

	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := reg.Registered("node:node-a"); !slices.Equal(got, []browsergateway.Digest{d}) {
		t.Errorf("after the restart and a keep, the gateway holds %x, want the session again", got)
	}

	if td, err := r.p.Destroy(t.Context(), spec.Name); err != nil || td != provider.TeardownStopped {
		t.Errorf("destroy: %v, %v", td, err)
	}
}

// A NODE ITS GATEWAY NO LONGER ADMITS HOLDS ITS SESSIONS' TEARDOWN (#2200): it cannot have the
// gateway forget them, so it proves nothing and ends nothing, its MicroVM left running and its
// record kept; once the gateway admits it again, the same destroy settles.
func TestARemovedNodeHoldsItsTeardownUntilItIsAdmittedAgain(t *testing.T) {
	t.Parallel()

	cert, identity := remoteTestKey(t, x509.ExtKeyUsageServerAuth)
	key, node := remoteTestKey(t, x509.ExtKeyUsageClientAuth)

	reg, addr, _, admission := remoteTestGateway(t, "127.0.0.1:0", cert, identity, node)

	r := newRigGateway(t, &browsergateway.RemoteControl{Address: addr, Pin: identity,
		Key: func() (tls.Certificate, error) { return key, nil }})
	spec := browserSpec(t, "billet-ws-removed", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	admission.Replace(reg, nil, nil)

	if td, err := r.p.Destroy(t.Context(), spec.Name); !errors.Is(err, browsergateway.ErrNotAdmitted) ||
		td != provider.TeardownRequested {
		t.Errorf("a destroy by a node its gateway no longer admits: %v, %v, want held on ErrNotAdmitted", td, err)
	}

	if slices.Contains(r.order, "terminate") {
		t.Errorf("a MicroVM was ended before its gateway forgot its session: %v", r.order)
	}

	_ = mustRecord(t, r.p, spec.Name)

	admission.Replace(reg, map[[32]byte]string{node: "node-a"}, nil)

	if td, err := r.p.Destroy(t.Context(), spec.Name); err != nil || td != provider.TeardownStopped {
		t.Errorf("a destroy once admitted again: %v, %v", td, err)
	}
}

// THE KEEPER HAS THE GATEWAY FORGET WHAT NO RECORD NAMES: a registration that landed after its
// destroy's forget (a cancelled launch's) is forgotten, and a recorded session's is kept.
func TestTheKeeperForgetsARegistrationNoRecordNames(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-kept", []string{"example.com"})

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	// ENDED BY ITS DESTROY, its bridge closed with it.
	t.Cleanup(func() {
		if _, err := r.p.Destroy(context.Background(), spec.Name); err != nil { //nolint:usetesting // t.Context() is cancelled before a cleanup runs
			t.Errorf("end the session: %v", err)
		}
	})

	kept := mustDigest(t, mustRecord(t, r.p, spec.Name))
	stray := browsergateway.Digest{9}

	r.g.mu.Lock()
	r.g.held[stray] = []string{"example.com"}
	r.g.mu.Unlock()

	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	r.g.mu.Lock()
	_, strayHeld := r.g.held[stray]
	_, keptHeld := r.g.held[kept]
	r.g.mu.Unlock()

	if strayHeld {
		t.Error("a registration no record names is still held")
	}

	if !keptHeld {
		t.Error("a recorded session's registration was forgotten")
	}
}

// A RECORDS DIRECTORY GONE FORGETS NOTHING: the keeper's sweep reads it as could-not-tell, never as
// no session held, so a mount lost never ends every session's way out.
func TestAKeeperWithoutItsRecordsForgetsNothing(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-gone", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	d := mustDigest(t, mustRecord(t, r.p, spec.Name))

	if err := os.RemoveAll(r.p.rs.dir); err != nil {
		t.Fatal(err)
	}

	if err := r.p.keepOnce(t.Context()); err == nil {
		t.Error("a keeper pass without its records directory answered nothing wrong")
	}

	r.g.mu.Lock()
	_, held := r.g.held[d]
	r.g.mu.Unlock()

	if !held {
		t.Error("a keeper pass without its records directory had the gateway forget a session")
	}
}

// A RECORD THAT CANNOT BE READ KEEPS THE SWEEP FROM WHAT IT MAY NAME: the keeper forgets nothing
// while any record is could-not-tell.
func TestAnUnreadableRecordKeepsTheSweepBack(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	stray := browsergateway.Digest{7}

	r.g.mu.Lock()
	r.g.held[stray] = nil
	r.g.mu.Unlock()

	if err := os.WriteFile(r.p.rs.path("billet-ws-garbled"), []byte("{not a record"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := r.p.keepOnce(t.Context()); err == nil {
		t.Error("a keeper pass over an unreadable record answered nothing wrong")
	}

	r.g.mu.Lock()
	_, held := r.g.held[stray]
	r.g.mu.Unlock()

	if !held {
		t.Error("a keeper pass over an unreadable record had the gateway forget a registration")
	}
}

// A REGISTRATION LANDING WHILE A DESTROY WAITS ON ITS TERMINATE IS FORGOTTEN BY THE KEEPER'S NEXT PASS:
// the destroy holds the name through its wait, and once its record is gone no record names it.
func TestARegistrationLandingDuringADestroyIsForgottenAfterIt(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-landed", []string{"example.com"})

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	d := mustDigest(t, mustRecord(t, r.p, spec.Name))

	r.l.terminating = make(chan struct{})
	r.l.release = make(chan struct{})

	done := make(chan error, 1)

	go func() {
		_, err := r.p.Destroy(t.Context(), spec.Name)
		done <- err
	}()

	<-r.l.terminating

	// A CANCELLED LAUNCH'S REGISTRATION, landing after the destroy's forget.
	r.g.mu.Lock()
	r.g.held[d] = []string{"example.com"}
	r.g.mu.Unlock()

	close(r.l.release)

	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	r.g.mu.Lock()
	_, held := r.g.held[d]
	r.g.mu.Unlock()

	if held {
		t.Error("a registration that landed during a destroy is still held after the keeper's next pass")
	}
}

// A RECORD GONE BETWEEN THE KEEPER'S LISTING AND ITS READ HOLDS ITS SWEEP BACK: listed, then not found,
// is could-not-tell, never a session the node does not hold.
func TestARecordGoneMidSweepKeepsTheSweepBack(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	first, second := browserSpec(t, "billet-ws-a", nil), browserSpec(t, "billet-ws-b", nil)

	for _, spec := range []provider.Spec{first, second} {
		if _, err := r.launch(t, spec); err != nil {
			t.Fatal(err)
		}
	}

	d := mustDigest(t, mustRecord(t, r.p, first.Name))
	stray := browsergateway.Digest{5}

	// THE FIRST REGISTERED AGAIN BY THE KEEPER, which removes the second's record as it does, after
	// the listing named it and before its read.
	r.g.mu.Lock()
	delete(r.g.held, d)
	r.g.held[stray] = nil
	r.g.onRegister = func() { _ = os.Remove(r.p.rs.path(second.Name)) }
	r.g.mu.Unlock()

	if err := r.p.keepOnce(t.Context()); err == nil || !strings.Contains(err.Error(), "between its listing and its read") {
		t.Errorf("a keeper pass whose record went mid-sweep: %v, want could-not-tell", err)
	}

	r.g.mu.Lock()
	_, held := r.g.held[stray]
	r.g.mu.Unlock()

	if !held {
		t.Error("a keeper pass whose record went mid-sweep had the gateway forget a registration")
	}
}
