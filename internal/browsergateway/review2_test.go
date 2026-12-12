package browsergateway

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// FORGETTING A SESSION CLOSES WHAT IT REACHED OUT WITH: an origin holding a plain request's answer
// back sees its connection closed once the session is forgotten.
func TestForgettingASessionClosesItsOriginsUnderWay(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.Close() })

	asked, closed := make(chan struct{}), make(chan struct{})

	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()

		if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
			return
		}

		close(asked)

		// NEVER ANSWERED: it waits for its connection to end.
		_, _ = io.Copy(io.Discard, c) //nolint:errcheck // its end is what the test waits for
		close(closed)
	}()

	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	cred := r.session(Rule{Hosts: []string{"listed.example"}})

	c, _ := r.open(cred)
	if _, err := io.WriteString(c, "GET http://listed.example:"+itoa(uint16(l.Addr().(*net.TCPAddr).Port))+"/ HTTP/1.1\r\n\r\n"); err != nil { //nolint:errcheck // a port, of a TCP listener
		t.Fatal(err)
	}

	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached its origin")
	}

	r.reg.Forget(testNode, digestOf(t, cred))

	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Error("a forgotten session's origin was left open")
	}
}

// A TUNNEL THAT KEEPS CARRYING IS KEPT: past its idle bound, one still carrying both ways is open.
func TestATunnelThatKeepsCarryingIsKept(t *testing.T) {
	t.Parallel()

	// AN IDLE BOUND OF SECONDS, carried over every 200 ms for longer than it: one stall of a
	// scheduler under -race never makes the tunnel idle.
	r := newRig(t, func(g *Gateway) { g.idle = 2 * time.Second })
	port := tlsOrigin(t, "listed.example")
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	c, br := r.open(r.session(Rule{Hosts: []string{"listed.example"}}))
	if code := connect(t, c, br, "listed.example:"+itoa(port)); code != http.StatusOK {
		t.Fatalf("the tunnel: %d", code)
	}

	tunnel := tlsClient(c, br, "listed.example")

	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if !echoesOn(tunnel) {
			t.Fatal("a tunnel still carrying was ended")
		}
	}
}

// AN AUTHORITY IS A HOST AND A PORT, OR A DEFAULT'S: an IPv6 address in brackets may name no port
// where a default applies; a CONNECT's needs one; a port of 0 or past 16 bits is none.
func TestAnAuthorityIsAHostAndAPort(t *testing.T) {
	t.Parallel()

	for authority, want := range map[string]target{
		"a.example:8080": {"a.example", 8080}, "A.Example": {"a.example", 80}, "[::1]": {"::1", 80}, "[::1]:81": {"::1", 81},
	} {
		if got, err := parseAuthority(authority, 80); err != nil || got != want {
			t.Errorf("%s: %+v, %v, want %+v", authority, got, err, want)
		}
	}

	for _, bad := range []string{"a.example:0", "a.example:65536", "::1", "a.example:", ":80"} {
		if got, err := parseAuthority(bad, 80); err == nil {
			t.Errorf("%s: %+v, want refused", bad, got)
		}
	}

	if got, err := parseAuthority("a.example", 0); err == nil {
		t.Errorf("a CONNECT's authority with no port: %+v, want refused", got)
	}
}

// THE GATEWAY'S END ENDS A CONNECTION WAITING FOR ITS NEXT REQUEST: Serve returns at once, never
// after the connection's own idle bound.
func TestTheGatewaysEndEndsAnIdleConnection(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	cred := r.session(Rule{})

	c, br := r.open(cred)
	if _, err := io.WriteString(c, "GET"); err != nil { // a head begun, never ended
		t.Fatal(err)
	}

	// THE SESSION'S CONNECTION IS CLAIMED before the gateway ends: an unclaimed one ends at once
	// with no session to wait for.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		r.reg.mu.Lock()
		claimed := 0
		for _, s := range r.reg.sessions {
			claimed += len(s.conns)
		}
		r.reg.mu.Unlock()

		if claimed > 0 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("the connection was never claimed")
		}
	}

	r.stop()

	select {
	case <-r.served:
	case <-time.After(5 * time.Second):
		t.Error("Serve did not return with a connection waiting for its next request")
	}

	_ = br
}

// A PLAIN REQUEST'S BODY IS READ UNDER ITS EXCHANGE'S BOUND, NOT ITS HEAD'S: a body that arrives
// after the head's bound has passed, within the exchange's, reaches its origin.
func TestAPlainRequestsBodyIsReadUnderItsExchangesBound(t *testing.T) {
	t.Parallel()

	r := newRig(t, func(g *Gateway) { g.head, g.exchange = 300*time.Millisecond, 10*time.Second })

	got := make(chan string, 1)
	port := rawOrigin(t, func(c net.Conn, _ *http.Request, body string) {
		got <- body

		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n") //nolint:errcheck // the test reads what arrived
	})
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	c, _ := r.open(r.session(Rule{Hosts: []string{"listed.example"}}))
	if _, err := io.WriteString(c, "POST http://listed.example:"+port+"/ HTTP/1.1\r\nContent-Length: 5\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	time.Sleep(time.Second) // past the head's bound

	if _, err := io.WriteString(c, "hello"); err != nil {
		t.Fatal(err)
	}

	select {
	case body := <-got:
		if body != "hello" {
			t.Errorf("the body reached its origin as %q", body)
		}
	case <-time.After(5 * time.Second):
		t.Error("a body sent after the head's bound never reached its origin")
	}
}

// A PLAIN REQUEST'S HOST THAT IS NOT ASCII IS REFUSED: on a session listing kite.example, a host
// spelled with U+212A KELVIN SIGN, raw or percent-encoded, is refused 403 and reaches nothing; its
// ASCII spelling in another case is carried.
func TestAPlainRequestsHostThatIsNotASCIIIsRefused(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	reached := make(chan string, 4)
	port := rawOrigin(t, func(c net.Conn, q *http.Request, _ string) {
		reached <- q.Host

		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n") //nolint:errcheck // the test reads what arrived
	})
	r.resolved["kite.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	cred := r.session(Rule{Hosts: []string{"kite.example"}})

	for _, host := range []string{"\u212aite.example", "%E2%84%AAite.example"} {
		c, br := r.open(cred)
		if code, _ := exchange(t, c, br, "GET http://"+host+":"+port+"/ HTTP/1.1\r\n\r\n"); code != http.StatusForbidden {
			t.Errorf("%q: %d, want 403", host, code)
		}
	}

	c, br := r.open(cred)
	if code, _ := exchange(t, c, br, "GET http://KITE.example:"+port+"/ HTTP/1.1\r\n\r\n"); code != http.StatusOK {
		t.Errorf("an ASCII host in upper case: %d, want 200", code)
	}

	select {
	case got := <-reached:
		if got != "KITE.example:"+port {
			t.Errorf("the origin was reached as %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the ASCII host never reached its origin")
	}

	select {
	case host := <-reached:
		t.Errorf("a refused host reached its origin as %q", host)
	default:
	}
}

// A RESPONSE HEAD WELL WITHIN THE BOUND IS CARRIED: a 32 KiB head from an origin reaches the
// browser whole.
func TestAResponseHeadWithinItsBoundIsCarried(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	long := strings.Repeat("c", 32<<10)
	port := rawOrigin(t, func(c net.Conn, _ *http.Request, _ string) {
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nX-Long: "+long+"\r\nContent-Length: 2\r\n\r\nok") //nolint:errcheck // the test reads what arrived
	})
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	c, br := r.open(r.session(Rule{Hosts: []string{"listed.example"}}))
	if code, body := exchange(t, c, br, "GET http://listed.example:"+port+"/ HTTP/1.1\r\n\r\n"); code != http.StatusOK || body != "ok" {
		t.Errorf("a 32 KiB response head: %d %q", code, body)
	}
}

// A SESSION REGISTERED AGAIN WITH ANOTHER RULE ENDS WHAT IT HOLDS OPEN: a tunnel opened under the
// old list ends once the list changes; registered again with the same list, it is kept.
func TestARuleChangedEndsWhatTheSessionHoldsOpen(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	port := tlsOrigin(t, "listed.example")
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	cred := r.session(Rule{Hosts: []string{"listed.example"}})

	c, br := r.open(cred)
	if code := connect(t, c, br, "listed.example:"+itoa(port)); code != http.StatusOK {
		t.Fatalf("the tunnel: %d", code)
	}

	tunnel := tlsClient(c, br, "listed.example")
	if !echoesOn(tunnel) {
		t.Fatal("the tunnel did not carry")
	}

	if err := r.reg.Register(testNode, digestOf(t, cred), Rule{Hosts: []string{"listed.example"}}); err != nil || !echoesOn(tunnel) {
		t.Errorf("registered again with the same list, the tunnel was ended: %v", err)
	}

	if err := r.reg.Register(testNode, digestOf(t, cred), Rule{Hosts: []string{"other.example"}}); err != nil {
		t.Fatal(err)
	}

	if echoesOn(tunnel) {
		t.Error("a tunnel opened under the old list carried on under the new one")
	}
}
