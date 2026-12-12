package browsergateway

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"testing"

	"github.com/billet-dev/billet/internal/microvmegress"
)

// THE GUEST'S FORWARDER AND THE GATEWAY, JOINED: a browser's CONNECT, made to the forwarder holding
// a session's credential and pinned to the gateway's key, reaches the gateway named by that
// credential, and through it a listed origin; an unlisted one is refused 403. Each half is tested
// elsewhere against a stand-in of the other; here each is the other's real one.
func TestTheForwarderAndTheGatewayJoined(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	port := tlsOrigin(t, "listed.example")
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	r.resolved["unlisted.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	cred := r.session(Rule{Hosts: []string{"listed.example"}})

	// THE GATEWAY'S KEY, as a grant pins it: the SHA-256 of its certificate's public key.
	probe, err := (&tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13}}).DialContext(t.Context(), "tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}

	leaf := probe.(*tls.Conn).ConnectionState().PeerCertificates[0] //nolint:errcheck // a TLS dialer's connection is a *tls.Conn
	_ = probe.Close()

	identity := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	if _, err := x509.ParsePKIXPublicKey(leaf.RawSubjectPublicKeyInfo); err != nil {
		t.Fatal(err)
	}

	grant := microvmegress.Grant{Credential: cred, Gateway: netip.MustParseAddrPort(r.addr), Identity: identity}

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan struct{})

	go func() {
		defer close(served)

		_ = microvmegress.Serve(ctx, l, microvmegress.PinnedDialer(grant), cred, slog.New(slog.DiscardHandler)) //nolint:errcheck // what it carries is the test's to judge
	}()

	t.Cleanup(func() {
		cancel()
		<-served
	})

	ask := func(authority string) (net.Conn, *bufio.Reader, int) {
		c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = c.Close() })

		br := bufio.NewReader(c)

		return c, br, connect(t, c, br, authority)
	}

	c, br, code := ask("listed.example:" + itoa(port))
	if code != http.StatusOK || !echoes(c, br, "listed.example") {
		t.Errorf("a listed name through the forwarder and the gateway: %d, and its TLS did not reach the origin", code)
	}

	if _, _, code := ask("unlisted.example:" + itoa(port)); code != http.StatusForbidden {
		t.Errorf("an unlisted name through the forwarder and the gateway: %d, want 403", code)
	}
}
