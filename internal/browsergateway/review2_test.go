package browsergateway

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/netip"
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
	if _, err := io.WriteString(c, "GET http://listed.example:"+itoa(uint16(l.Addr().(*net.TCPAddr).Port))+"/ HTTP/1.1\r\n\r\n"); err != nil { //nolint:gosec // a port
		t.Fatal(err)
	}

	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached its origin")
	}

	r.reg.Forget(cred)

	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Error("a forgotten session's origin was left open")
	}
}

// A TUNNEL THAT KEEPS CARRYING IS KEPT: past its idle bound, one still carrying both ways is open.
func TestATunnelThatKeepsCarryingIsKept(t *testing.T) {
	t.Parallel()

	r := newRig(t, func(g *Gateway) { g.idle = 300 * time.Millisecond })
	port := tlsOrigin(t, "listed.example")
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	c, br := r.open(r.session(Rule{Hosts: []string{"listed.example"}}))
	if code := connect(t, c, br, "listed.example:"+itoa(port)); code != http.StatusOK {
		t.Fatalf("the tunnel: %d", code)
	}

	tunnel := tlsClient(c, br, "listed.example")

	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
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
