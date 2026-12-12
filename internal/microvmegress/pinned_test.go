package microvmegress

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"crypto/tls"
	"net/http/httptest"
)

// A PINNED DIALER REACHES ONLY THE GATEWAY ITS GRANT PINS: a gateway whose certificate's key is
// the one pinned is reached, over TLS 1.3, its preamble and what follows carried; one holding
// any other key, whatever its name or authority, is refused before anything is written.
func TestAPinnedDialerReachesOnlyThePinnedGateway(t *testing.T) {
	t.Parallel()

	gw := httptest.NewUnstartedServer(nil)
	gw.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	gw.StartTLS()
	t.Cleanup(gw.Close)

	// THE TEST'S OWN TLS LISTENER on the server's certificate, echoing what it is sent.
	l, err := tls.Listen("tcp", "127.0.0.1:0", gw.TLS)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.Close() })

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}

			go func() {
				defer func() { _ = c.Close() }()

				_, _ = io.Copy(c, c) //nolint:errcheck // the echo ends with its client
			}()
		}
	}()

	pinned := sha256.Sum256(gw.Certificate().RawSubjectPublicKeyInfo)
	addr := netip.MustParseAddrPort(l.Addr().String())

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	c, err := PinnedDialer(Grant{Credential: marked(t), Gateway: addr, Identity: pinned})(ctx)
	if err != nil {
		t.Fatalf("the pinned gateway: %v", err)
	}

	defer func() { _ = c.Close() }()

	tc, isTLS := c.(*tls.Conn)
	if !isTLS {
		t.Fatalf("a pinned connection is a %T", c)
	}

	if state := tc.ConnectionState(); state.Version != tls.VersionTLS13 {
		t.Errorf("TLS version %x, want 1.3", state.Version)
	}

	if _, err := c.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}

	one := make([]byte, 1)
	if _, err := io.ReadFull(c, one); err != nil || one[0] != 'x' {
		t.Errorf("through the pinned connection: %q, %v", one, err)
	}

	other := pinned
	other[0] ^= 0xff

	if _, err := PinnedDialer(Grant{Credential: marked(t), Gateway: addr, Identity: other})(ctx); !errors.Is(err, ErrGatewayIdentity) {
		t.Errorf("a gateway holding another key: %v, want ErrGatewayIdentity", err)
	}

	// A GATEWAY THAT SPEAKS NOTHING PAST TLS 1.2, its key the pinned one, is refused all the same.
	old, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: gw.TLS.Certificates, MaxVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = old.Close() })

	go func() {
		for {
			c, err := old.Accept()
			if err != nil {
				return
			}

			go func() {
				defer func() { _ = c.Close() }()

				_ = c.(*tls.Conn).HandshakeContext(t.Context()) //nolint:errcheck // the client refuses it
			}()
		}
	}()

	if _, err := PinnedDialer(Grant{Credential: marked(t), Gateway: netip.MustParseAddrPort(old.Addr().String()),
		Identity: pinned})(ctx); err == nil || !strings.Contains(err.Error(), "tls:") {
		t.Errorf("a gateway speaking TLS 1.2: %v, want it refused in TLS", err)
	}

	// A PLAIN LISTENER, no TLS at all, is no gateway either.
	plain, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = plain.Close() })

	go func() {
		c, err := plain.Accept()
		if err == nil {
			_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n")) //nolint:errcheck // what it says is refused
			_ = c.Close()
		}
	}()

	if _, err := PinnedDialer(Grant{Credential: marked(t), Gateway: netip.MustParseAddrPort(plain.Addr().String()),
		Identity: pinned})(ctx); err == nil || !strings.Contains(err.Error(), "tls:") {
		t.Errorf("a listener without TLS: %v, want it refused in TLS", err)
	}
}
