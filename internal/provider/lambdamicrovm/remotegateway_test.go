package lambdamicrovm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"log/slog"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/browsergateway"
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
// as "node-a", until the answered stop.
func remoteTestGateway(t *testing.T, addr string, cert tls.Certificate, identity, node [32]byte) (
	*browsergateway.Registry, string, func(),
) {
	t.Helper()

	l, err := tls.Listen("tcp", addr, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true})
	if err != nil {
		t.Fatal(err)
	}

	reg := browsergateway.NewRegistry()
	s := &browsergateway.ControlServer{Registry: reg, Identity: identity, Log: slog.New(slog.DiscardHandler),
		Admit: func(int) bool { return false }, Remote: browsergateway.NewAdmission(map[[32]byte]string{node: "node-a"}, nil)}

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

	return reg, l.Addr().String(), stop
}

// THE KEEPER REGISTERS AGAIN WHAT A RESTARTED GATEWAY ON ANOTHER HOST LOST (#2200): the provider
// reaches its gateway over the remote channel as it reaches a local one, its session registered
// under the node's name, and once the gateway restarts holding nothing, the keeper registers it
// again with its list.
func TestTheKeeperRegistersAgainThroughARemoteGateway(t *testing.T) {
	t.Parallel()

	cert, identity := remoteTestKey(t, x509.ExtKeyUsageServerAuth)
	key, node := remoteTestKey(t, x509.ExtKeyUsageClientAuth)

	reg, addr, stop := remoteTestGateway(t, "127.0.0.1:0", cert, identity, node)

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

	reg, _, _ = remoteTestGateway(t, addr, cert, identity, node)

	if err := r.p.keepOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := reg.Registered("node:node-a"); !slices.Equal(got, []browsergateway.Digest{d}) {
		t.Errorf("after the restart and a keep, the gateway holds %x, want the session again", got)
	}
}
