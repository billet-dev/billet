package browsergateway

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/microvmegress"
)

// selfSigned is a TLS certificate for names, signed by its own key.
func selfSigned(t *testing.T, names ...string) tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// names resolves each name the map holds to its addresses, and refuses any other.
type names map[string][]netip.Addr

func (n names) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	host, ok := strings.CutSuffix(host, ".")
	if !ok {
		return nil, errors.New("a name not fully qualified")
	}

	if a, ok := n[host]; ok {
		return a, nil
	}

	return nil, errors.New("no such host")
}

// rig is a gateway on the loopback behind TLS, its sessions' origins on the loopback too (which
// its reachable rule admits for the test, as a public address is in production), and the port each
// origin listens on.
type rig struct {
	t        *testing.T
	stop     context.CancelFunc
	served   chan struct{}
	g        *Gateway
	reg      *Registry
	addr     string
	resolved names
}

func newRig(t *testing.T, opts ...func(*Gateway)) *rig {
	t.Helper()

	return newRigWith(t, nil, nil, opts...)
}

// newRigWith is newRig with its own resolver (nil: the rig's names) and denied prefixes, each opt
// applied to the gateway before it serves.
func newRigWith(t *testing.T, resolver Resolver, deny []netip.Prefix, opts ...func(*Gateway)) *rig {
	t.Helper()

	reg := NewRegistry()
	r := &rig{t: t, reg: reg, resolved: names{}}

	if resolver == nil {
		resolver = r.resolved
	}

	g, err := New(Config{Registry: reg, Resolver: resolver, Deny: deny, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	r.g = g

	g.reachable = func(a netip.Addr) bool { return a.Unmap() == netip.MustParseAddr("127.0.0.1") }

	for _, opt := range opts {
		opt(g)
	}

	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{selfSigned(t, "gateway")},
		MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		_ = g.Serve(ctx, l) //nolint:errcheck // what it serves is the test's to judge
	}()

	r.stop, r.served = cancel, done

	t.Cleanup(func() {
		cancel()
		<-done
	})

	r.addr = l.Addr().String()

	return r
}

// open is a connection to the gateway naming the session cred.
func (r *rig) open(cred microvmegress.Credential) (net.Conn, *bufio.Reader) {
	r.t.Helper()

	c, err := (&tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13}}).DialContext(r.t.Context(), "tcp", r.addr)
	if err != nil {
		r.t.Fatal(err)
	}

	r.t.Cleanup(func() { _ = c.Close() })

	p, err := microvmegress.AppendPreamble(nil, cred)
	if err != nil {
		r.t.Fatal(err)
	}

	if _, err := c.Write(p); err != nil {
		r.t.Fatal(err)
	}

	return c, bufio.NewReader(c)
}

// session is a registered session's credential.
func (r *rig) session(rule Rule) microvmegress.Credential {
	r.t.Helper()

	cred, err := microvmegress.NewCredential()
	if err != nil {
		r.t.Fatal(err)
	}

	if err := r.reg.Register(testNode, digestOf(r.t, cred), rule); err != nil {
		r.t.Fatal(err)
	}

	return cred
}

// tlsOrigin is a TLS echo server on the loopback for name, answering the port it listens on.
func tlsOrigin(t *testing.T, name string) uint16 {
	t.Helper()

	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{selfSigned(t, name)}})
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
				defer c.Close()

				_, _ = io.Copy(c, c) //nolint:errcheck // an echo ends with its connection
			}()
		}
	}()

	return uint16(l.Addr().(*net.TCPAddr).Port) //nolint:errcheck // a port, of a TCP listener
}

// statusOf is the status of the response r starts with.
func statusOf(t *testing.T, br *bufio.Reader) int {
	t.Helper()

	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		return 0
	}

	_ = resp.Body.Close()

	return resp.StatusCode
}

// connect asks the gateway for a tunnel to authority on c, answering its status.
func connect(t *testing.T, c net.Conn, br *bufio.Reader, authority string) int {
	t.Helper()

	if _, err := io.WriteString(c, "CONNECT "+authority+" HTTP/1.1\r\nHost: "+authority+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	return statusOf(t, br)
}

// echoes is whether a TLS client naming name through the tunnel on c reaches an echo.
// tlsClient is a TLS client naming name through the tunnel on c.
func tlsClient(c net.Conn, br *bufio.Reader, name string) *tls.Conn {
	return tls.Client(&bufferedConn{Conn: c, r: br}, &tls.Config{ServerName: name, InsecureSkipVerify: true})
}

func echoes(c net.Conn, br *bufio.Reader, name string) bool {
	return echoesOn(tls.Client(&bufferedConn{Conn: c, r: br}, &tls.Config{ServerName: name, InsecureSkipVerify: true}))
}

// echoesOn is whether tc, a TLS client through a tunnel, reaches an echo.
func echoesOn(tc *tls.Conn) bool {
	if err := tc.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return false
	}

	if _, err := io.WriteString(tc, "ping"); err != nil {
		return false
	}

	got := make([]byte, 4)
	if _, err := io.ReadFull(tc, got); err != nil {
		return false
	}

	return string(got) == "ping"
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// A LISTED SESSION'S TUNNEL REACHES ONLY ITS LISTED NAMES, AND ONLY AS THE NAME IT WAS OPENED FOR:
// a listed name is tunnelled and its TLS reaches the origin; an unlisted one is refused 403 before
// anything is resolved; an address named literally is refused; and a tunnel whose ClientHello
// names another server than it was opened for (#1641), on a listed name's own address, carries
// nothing.
func TestAListedSessionsTunnelReachesOnlyItsNamesAsThemselves(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	port := tlsOrigin(t, "listed.example")
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	r.resolved["unlisted.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	cred := r.session(Rule{Hosts: []string{"listed.example"}})
	authority := func(host string) string { return net.JoinHostPort(host, itoa(port)) }

	c, br := r.open(cred)
	if code := connect(t, c, br, authority("listed.example")); code != http.StatusOK || !echoes(c, br, "listed.example") {
		t.Errorf("a listed name: %d, and its TLS did not reach the origin", code)
	}

	c, br = r.open(cred)
	if code := connect(t, c, br, authority("unlisted.example")); code != http.StatusForbidden {
		t.Errorf("an unlisted name: %d, want 403", code)
	}

	c, br = r.open(cred)
	if code := connect(t, c, br, authority("127.0.0.1")); code != http.StatusForbidden {
		t.Errorf("an address named literally by a listed session: %d, want 403", code)
	}

	c, br = r.open(cred)
	if code := connect(t, c, br, authority("listed.example")); code != http.StatusOK || echoes(c, br, "unlisted.example") {
		t.Errorf("a tunnel opened for a listed name naming another server: %d, and it was carried", code)
	}
}

// AN OPEN SESSION REACHES ANY NAME, OR ADDRESS, THAT RESOLVES TO ONE IT MAY REACH, AND NOTHING
// ELSE: a name is tunnelled whatever server its TLS names; an address named literally is held as
// itself; a name resolving only to an address it may not reach, or not resolving at all, is
// refused 403.
func TestAnOpenSessionReachesOnlyAddressesItMay(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	port := tlsOrigin(t, "any.example")
	r.resolved["any.example"] = []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("127.0.0.1")}
	r.resolved["private.example"] = []netip.Addr{netip.MustParseAddr("10.0.0.1")}
	r.resolved["bad_name.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")} // reachable, yet no host name

	cred := r.session(Rule{})
	authority := func(host string) string { return net.JoinHostPort(host, itoa(port)) }

	c, br := r.open(cred)
	if code := connect(t, c, br, authority("any.example")); code != http.StatusOK || !echoes(c, br, "other.example") {
		t.Errorf("an open session's name: %d, and it was not carried", code)
	}

	c, br = r.open(cred)
	if code := connect(t, c, br, authority("127.0.0.1")); code != http.StatusOK || !echoes(c, br, "x.example") {
		t.Errorf("an address it may reach, named literally: %d", code)
	}

	for _, refused := range []string{"private.example", "missing.example", "10.0.0.1", "bad_name.example"} {
		c, br = r.open(cred)
		if code := connect(t, c, br, authority(refused)); code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", refused, code)
		}
	}
}

// AN UNKNOWN SESSION IS ANSWERED NOTHING, NEVER ASKED FOR A CREDENTIAL: a preamble naming a
// session never registered, one forgotten, or no preamble at all ends the connection with no byte
// written; and forgetting a session ends a tunnel it holds open.
func TestAnUnknownSessionIsAnsweredNothing(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	port := tlsOrigin(t, "listed.example")
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	stranger, err := microvmegress.NewCredential()
	if err != nil {
		t.Fatal(err)
	}

	answered := func(c net.Conn, br *bufio.Reader) bool {
		if _, err := io.WriteString(c, "CONNECT listed.example:"+itoa(port)+" HTTP/1.1\r\n\r\n"); err != nil {
			return false
		}

		if err := c.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return false
		}

		_, err := br.ReadByte()

		return err == nil
	}

	if c, br := r.open(stranger); answered(c, br) {
		t.Error("a session never registered was answered")
	}

	cred := r.session(Rule{Hosts: []string{"listed.example"}})

	c, br := r.open(cred)
	code := connect(t, c, br, "listed.example:"+itoa(port))
	tunnel := tls.Client(&bufferedConn{Conn: c, r: br}, &tls.Config{ServerName: "listed.example", InsecureSkipVerify: true})

	if code != http.StatusOK || !echoesOn(tunnel) {
		t.Fatalf("a registered session's tunnel: %d", code)
	}

	r.reg.Forget(testNode, digestOf(t, cred))

	// THE SAME TUNNEL, ITS TLS ALREADY MADE, CARRIES NOTHING ONCE ITS SESSION IS FORGOTTEN.
	if echoesOn(tunnel) {
		t.Error("a forgotten session's tunnel still carried")
	}

	if c, br := r.open(cred); answered(c, br) {
		t.Error("a forgotten session was answered")
	}

	raw, err := (&tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13}}).DialContext(t.Context(), "tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()

	if answered(raw, bufio.NewReader(raw)) {
		t.Error("a connection with no preamble was answered")
	}
}

// A PLAIN REQUEST IS JUDGED ALONE AND SENT ON AS ITS AUTHORITY, WITHOUT ITS HOP'S HEADERS: each
// request on one connection is judged by its own name, the origin sees the authority as its Host
// whatever the request's Host line said, no Proxy-Authorization, and the path in origin form; an
// unlisted name's request is refused 403 and ends the connection; an origin's 407 is answered 502.
func TestAPlainRequestIsJudgedAloneAndSentOnAsItsAuthority(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	seen := make(chan *http.Request, 4)

	origin := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		seen <- q

		if q.URL.Path == "/proxy-auth" {
			w.WriteHeader(http.StatusProxyAuthRequired)

			return
		}

		_, _ = io.WriteString(w, "hello "+q.URL.Path) //nolint:errcheck // the test reads what arrived
	})}

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = origin.Serve(l) }() //nolint:errcheck // it serves until closed

	t.Cleanup(func() { _ = origin.Close() })

	port := itoa(uint16(l.Addr().(*net.TCPAddr).Port)) //nolint:errcheck // a port, of a TCP listener
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	r.resolved["unlisted.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	cred := r.session(Rule{Hosts: []string{"listed.example"}})
	c, br := r.open(cred)

	get := func(host, path, hostLine string) (int, string) {
		_, _ = io.WriteString(c, "GET http://"+host+":"+port+path+" HTTP/1.1\r\nHost: "+hostLine+ //nolint:errcheck // the response read says
			"\r\nProxy-Authorization: Basic c2VjcmV0\r\nProxy-Connection: keep-alive\r\n\r\n")

		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			return 0, ""
		}
		defer resp.Body.Close()

		b, _ := io.ReadAll(resp.Body) //nolint:errcheck // what could be read

		return resp.StatusCode, string(b)
	}

	for _, path := range []string{"/one", "/two"} {
		code, body := get("listed.example", path, "elsewhere.example")
		if code != http.StatusOK || body != "hello "+path {
			t.Fatalf("a listed name's request %s: %d %q", path, code, body)
		}

		q := <-seen
		if q.Host != "listed.example:"+port || q.Header.Get("Proxy-Authorization") != "" || q.Header.Get("Proxy-Connection") != "" ||
			q.RequestURI != path {
			t.Errorf("the origin saw Host %q, Proxy-Authorization %q, Proxy-Connection %q, request URI %q", q.Host,
				q.Header.Get("Proxy-Authorization"), q.Header.Get("Proxy-Connection"), q.RequestURI)
		}
	}

	if code, _ := get("listed.example", "/proxy-auth", "listed.example"); code != http.StatusBadGateway {
		t.Errorf("an origin's 407: answered %d, want 502", code)
	}

	<-seen // the 407's own request, which reached its origin

	c, br = r.open(cred)
	if code, _ := get("unlisted.example", "/", "listed.example"); code != http.StatusForbidden {
		t.Errorf("an unlisted name's request on a listed session's connection: %d, want 403", code)
	}

	select {
	case q := <-seen:
		t.Errorf("a refused request reached the origin: %s", q.URL.Path)
	default:
	}
}

func itoa(p uint16) string { return strconvItoa(int(p)) }

// AN ADDRESS THE SESSION MAY NOT REACH IS REFUSED WHERE SOMETHING ANSWERS AT IT: an open session's
// name that resolves only there, or the address named literally, is refused 403 though an origin
// listens at it; and a name that is no host name is refused before the resolver is asked, though it
// would answer.
func TestAnAddressTheSessionMayNotReachIsRefusedWhereSomethingAnswers(t *testing.T) {
	t.Parallel()

	// ONLY ANOTHER LOOPBACK ADDRESS IS REACHABLE: the origin's own is not.
	r := newRig(t, func(g *Gateway) {
		g.reachable = func(a netip.Addr) bool { return a.Unmap() == netip.MustParseAddr("127.0.0.2") }
	})
	port := tlsOrigin(t, "any.example")
	r.resolved["unreachable.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	r.resolved["bad_name.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	cred := r.session(Rule{})

	for _, host := range []string{"unreachable.example", "127.0.0.1", "bad_name.example"} {
		c, br := r.open(cred)
		if code := connect(t, c, br, net.JoinHostPort(host, itoa(port))); code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", host, code)
		}
	}
}

// digestOf is cred's digest, as a node registers it.
func digestOf(t *testing.T, cred microvmegress.Credential) Digest {
	t.Helper()

	d, err := cred.Digest()
	if err != nil {
		t.Fatal(err)
	}

	return d
}

// testNode is the registrant the tests register as.
const testNode = "node-1"
