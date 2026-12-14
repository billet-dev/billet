package browsergateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"
)

// portedListener hands out connections whose original port is port, as a node's listener of
// redirected connections does; with no port, connections that cannot say one.
type portedListener struct {
	net.Listener
	port uint16
}

func (l portedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil || l.port == 0 {
		return c, err
	}

	return portedConn{Conn: c, port: l.port}, nil
}

type portedConn struct {
	net.Conn
	port uint16
}

func (c portedConn) OriginalPort() (uint16, error) { return c.port, nil }

// interceptRig is a gateway serving one listed session's intercepted connections, as if each had
// been opened to port; its origins on the loopback, which its reachable rule admits for the test.
type interceptRig struct {
	t        *testing.T
	addr     string
	resolved names
}

func newInterceptRig(t *testing.T, hosts []string, port uint16) *interceptRig {
	t.Helper()

	reg, resolved := NewRegistry(), names{}

	g, err := New(Config{Registry: reg, Resolver: resolved, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	g.reachable = func(a netip.Addr) bool { return a.Unmap() == netip.MustParseAddr("127.0.0.1") }

	d := Digest{7}
	if err := reg.Register("node", d, Rule{Hosts: hosts}); err != nil {
		t.Fatal(err)
	}

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)

	go func() { served <- g.ServeIntercepted(ctx, portedListener{Listener: l, port: port}, d) }()

	t.Cleanup(func() {
		cancel()
		<-served
	})

	return &interceptRig{t: t, addr: l.Addr().String(), resolved: resolved}
}

// open is a connection to the gateway, as the guest's redirected connection reaches it.
func (r *interceptRig) open() net.Conn {
	r.t.Helper()

	c, err := (&net.Dialer{}).DialContext(r.t.Context(), "tcp", r.addr)
	if err != nil {
		r.t.Fatal(err)
	}

	r.t.Cleanup(func() { _ = c.Close() })

	return c
}

// AN INTERCEPTED TLS CONNECTION IS ITS SERVER NAME'S (#1641): a listed name is carried to where the
// gateway resolves it on the port the guest asked for, its hello whole; an unlisted name, on a listed
// name's own address, and a hello naming no server carry nothing.
func TestAnInterceptedTLSConnectionIsItsServerNames(t *testing.T) {
	t.Parallel()

	port := tlsOrigin(t, "listed.example")
	r := newInterceptRig(t, []string{"listed.example"}, port)
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	r.resolved["unlisted.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	tlsTo := func(name string) bool {
		c := r.open()

		return echoesOn(tls.Client(c, &tls.Config{ServerName: name, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}))
	}

	if !tlsTo("listed.example") {
		t.Error("a listed name's intercepted TLS was not carried")
	}

	if tlsTo("unlisted.example") {
		t.Error("an unlisted name's intercepted TLS, on a listed name's own address, was carried")
	}

	// NO SERVER NAMED: Go's client sends none for an empty name.
	if tlsTo("") {
		t.Error("an intercepted hello naming no server was carried")
	}
}

// AN INTERCEPTED PLAIN CONNECTION IS EACH REQUEST'S HOST (#1641): a listed Host is carried on the port
// the guest asked for; an unlisted Host on the same kept-alive connection is refused 403; and a
// CONNECT, which asks a proxy rather than an origin, is refused.
func TestAnInterceptedPlainConnectionIsEachRequestsHost(t *testing.T) {
	t.Parallel()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.WriteString(w, "host "+req.Host) //nolint:errcheck // a test origin's answer
	}))
	t.Cleanup(origin.Close)

	ap := netip.MustParseAddrPort(strings.TrimPrefix(origin.URL, "http://"))
	r := newInterceptRig(t, []string{"listed.example"}, ap.Port())
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	r.resolved["unlisted.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	c := r.open()
	br := bufio.NewReader(c)

	ask := func(host string) (int, string) {
		t.Helper()

		if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}

		if _, err := io.WriteString(c, "GET /x HTTP/1.1\r\nHost: "+host+"\r\n\r\n"); err != nil {
			return 0, ""
		}

		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			return 0, ""
		}

		defer resp.Body.Close()

		body, _ := io.ReadAll(resp.Body) //nolint:errcheck // what it read is the test's to judge

		return resp.StatusCode, string(body)
	}

	if code, body := ask("listed.example"); code != 200 || body != "host listed.example" {
		t.Errorf("a listed Host's request answered %d %q", code, body)
	}

	// A HOST NAMING ITS CONNECTION'S OWN PORT, as a browser does off port 80: carried, as itself.
	if code, body := ask("listed.example:" + strconv.Itoa(int(ap.Port()))); code != 200 ||
		body != "host listed.example:"+strconv.Itoa(int(ap.Port())) {
		t.Errorf("a Host naming its connection's own port answered %d %q", code, body)
	}

	// A BRACKETED NAME IS SENT AS THE NAME JUDGED.
	if code, body := ask("[listed.example]"); code != 200 || body != "host listed.example" {
		t.Errorf("a bracketed Host reached its origin as %q, not the name judged", body)
	}

	if code, _ := ask("unlisted.example"); code != 403 {
		t.Errorf("an unlisted Host's request on the same connection answered %d, want 403", code)
	}

	// A HOST NAMING ANOTHER PORT than the one the connection was opened to, where an origin answers
	// (as mail's would): never dialled.
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "elsewhere") //nolint:errcheck // a test origin's answer
	}))
	t.Cleanup(elsewhere.Close)

	other := r.open()
	obr := bufio.NewReader(other)

	if err := other.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(other, "GET / HTTP/1.1\r\nHost: listed.example:"+
		strings.TrimPrefix(elsewhere.URL, "http://127.0.0.1:")+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	if got := statusOf(t, obr); got != 403 {
		t.Errorf("a request whose Host names another port, where an origin answers, answered %d, want 403", got)
	}

	connect := r.open()
	cbr := bufio.NewReader(connect)

	if err := connect.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(connect, "CONNECT listed.example:"+strconv.Itoa(int(ap.Port()))+
		" HTTP/1.1\r\nHost: listed.example\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	if got := statusOf(t, cbr); got != 403 {
		t.Errorf("an intercepted CONNECT answered %d, want 403", got)
	}
}

// A CONNECTION WHOSE ORIGINAL PORT CANNOT BE SAID IS ANSWERED NOTHING: its listener is not a node's.
func TestAnInterceptedConnectionWithNoPortIsAnsweredNothing(t *testing.T) {
	t.Parallel()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	t.Cleanup(origin.Close)

	r := newInterceptRig(t, []string{"listed.example"}, 0)
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	c := r.open()

	if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: listed.example\r\n\r\n"); err != nil {
		return
	}

	if got := statusOf(t, bufio.NewReader(c)); got != 0 {
		t.Errorf("a connection with no original port was answered %d", got)
	}
}

// AN INTERCEPTED TUNNEL CARRIES A BODY PAST ITS HEAD'S BOUND (#1641): once its hello named a listed
// server, a megabyte crosses it whole, as an upload or a long-lived connection would.
func TestAnInterceptedTunnelCarriesABodyPastItsHeadsBound(t *testing.T) {
	t.Parallel()

	port := tlsOrigin(t, "listed.example")
	r := newInterceptRig(t, []string{"listed.example"}, port)
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	tc := tls.Client(r.open(), &tls.Config{ServerName: "listed.example", InsecureSkipVerify: true,
		MinVersion: tls.VersionTLS12})
	if err := tc.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}

	body := make([]byte, 1<<20)
	for i := range body {
		body[i] = byte(i)
	}

	sent := make(chan error, 1)

	go func() {
		_, err := tc.Write(body)
		sent <- err
	}()

	got := make([]byte, len(body))
	if _, err := io.ReadFull(tc, got); err != nil || !bytes.Equal(got, body) {
		t.Errorf("a megabyte through an intercepted tunnel came back %v", err)
	}

	if err := <-sent; err != nil {
		t.Errorf("a megabyte into an intercepted tunnel: %v", err)
	}
}
