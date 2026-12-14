package egress

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/billet-dev/billet/internal/browsergateway"
)

// realPublic is an address of the public internet the sandbox routes to its own internet beyond the
// host, never the world's: the gateway dials public addresses alone.
var realPublic = netip.MustParseAddr("9.9.9.9")

// A LISTED BROWSER SESSION'S TCP IS HELD TO THE NAME IT CARRIES, ON A REAL KERNEL (#1641): a
// workspace's TLS to a listed name's own address is carried only when its ClientHello names that
// name, never another host served from the same address, and its plain HTTP only for a listed
// Host; the controls first, unlisted, so it is the redirect and the node's gateway that refuse.
func TestRealEgressHoldsABrowserSessionsTCPToTheNameItCarries(t *testing.T) { //nolint:paralleltest // it owns the namespace's firewall.
	if _, ok := enterRealHost(t); !ok {
		return
	}

	dropTables(t)

	n := newRealNetwork(t, Routed)

	// THE PUBLIC ADDRESS ON THE INTERNET BEYOND THE HOST, and a TLS and an HTTP origin on it.
	sh(t, "ip", "-n", n.netNS, "addr", "add", realPublic.String()+"/32", "dev", "lo")
	takeAway("ip", "route", "del", realPublic.String()+"/32")
	sh(t, "ip", "route", "add", realPublic.String()+"/32", "via", "192.0.3.2")
	t.Cleanup(func() { takeAway("ip", "route", "del", realPublic.String()+"/32") })

	inNamespace(t, n.netNS, func() {
		realTLSEcho(t, netip.AddrPortFrom(realPublic, 443))
		realHTTPOrigin(t, netip.AddrPortFrom(realPublic, 80))
	})

	n.upstream.mu.Lock()
	n.upstream.answer = realPublic
	n.upstream.mu.Unlock()

	// THE GUARD ADMITS WHAT EGRESS'S REDIRECT MARKED, ahead of its drop of the guest's own traffic,
	// as the workspace host rules order them.
	addGuardRules(t, fmt.Sprintf("insert rule inet billet_guard input iifname %q ct status dnat ct mark and %#x == %#x "+
		"accept\n", n.network, GuestMarkMask, GuestMarkBase))

	// THE CONTROLS: unlisted, the guest reaches the origin naming any host at all.
	if !n.tlsEchoes(realPublic, "unlisted.test") {
		t.Fatal("control: the guest's TLS naming an unlisted host did not reach the origin before any list")
	}

	h := realHost(t, t.TempDir(), WithInterceptor(browsergateway.NewNodeInterceptor(slog.Default())))
	a := realAttachment(n, Routed)

	p, err := CompileHosts([]string{"listed.test"})
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), a, p); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	// ITS NAME ANSWERED, so its address is admitted to the redirect.
	n.mustResolve("udp4", "listed.test.", dnsmessage.RCodeSuccess)

	if !n.tlsEchoes(realPublic, "listed.test") {
		t.Error("the guest's TLS naming its listed host did not reach the origin through its gateway")
	}

	if n.tlsEchoes(realPublic, "unlisted.test") {
		t.Error("the guest's TLS naming an unlisted host, on its listed host's own address, reached the origin")
	}

	if got := n.httpStatus(realPublic, "listed.test"); got != http.StatusOK {
		t.Errorf("the guest's plain request for its listed host answered %d, want 200", got)
	}

	if got := n.httpStatus(realPublic, "unlisted.test"); got != http.StatusForbidden {
		t.Errorf("the guest's plain request for an unlisted host answered %d, want 403", got)
	}
}

// tlsEchoes says whether a TLS client in the guest, naming name, reaches an echo at addr:443.
func (n *realNetwork) tlsEchoes(addr netip.Addr, name string) bool {
	ok := false

	inNamespace(n.t, n.guestNS, func() {
		c, err := (&net.Dialer{Timeout: 5 * time.Second}).Dial("tcp4", netip.AddrPortFrom(addr, 443).String())
		if err != nil {
			return
		}
		defer c.Close()

		tc := tls.Client(c, &tls.Config{ServerName: name, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12})
		if tc.SetDeadline(time.Now().Add(10*time.Second)) != nil {
			return
		}

		if _, err := io.WriteString(tc, "ping"); err != nil {
			return
		}

		got := make([]byte, 4)
		ok = func() bool { _, err := io.ReadFull(tc, got); return err == nil }() && string(got) == "ping"
	})

	return ok
}

// httpStatus is the status a plain request from the guest for host answers at addr:80, zero when
// none came.
func (n *realNetwork) httpStatus(addr netip.Addr, host string) int {
	status := 0

	inNamespace(n.t, n.guestNS, func() {
		c, err := (&net.Dialer{Timeout: 5 * time.Second}).Dial("tcp4", netip.AddrPortFrom(addr, 80).String())
		if err != nil {
			return
		}
		defer c.Close()

		if c.SetDeadline(time.Now().Add(10*time.Second)) != nil {
			return
		}

		if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: "+host+"\r\nConnection: close\r\n\r\n"); err != nil {
			return
		}

		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			return
		}

		_ = resp.Body.Close()
		status = resp.StatusCode
	})

	return status
}

// realTLSEcho is a TLS echo server on addr, its certificate its own, until the test ends.
func realTLSEcho(t *testing.T, addr netip.AddrPort) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"listed.test", "unlisted.test"}}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	l, err := tls.Listen("tcp4", addr.String(), &tls.Config{MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
	if err != nil {
		t.Fatalf("listen on %s: %v", addr, err)
	}

	done := make(chan struct{})

	t.Cleanup(func() {
		_ = l.Close()
		<-done
	})

	go func() {
		defer close(done)

		for {
			c, err := l.Accept()
			if err != nil {
				return
			}

			go func() {
				defer c.Close()

				_ = c.SetDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck // a test origin's bound
				_, _ = io.Copy(c, c)                                //nolint:errcheck // an echo, until its peer closes
			}()
		}
	}()
}

// realHTTPOrigin is an HTTP server on addr answering 200, until the test ends.
func realHTTPOrigin(t *testing.T, addr netip.AddrPort) {
	t.Helper()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", addr.String())
	if err != nil {
		t.Fatalf("listen on %s: %v", addr, err)
	}

	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })}
	done := make(chan struct{})

	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})

	go func() {
		defer close(done)

		_ = srv.Serve(l) //nolint:errcheck // it ends when the test closes it
	}()
}
