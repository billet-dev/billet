package browsergateway

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/microvmegress"
)

// A SESSION HOLDS AT MOST ITS BOUND OF CONNECTIONS: one past it is refused, and one released makes
// room again.
func TestASessionHoldsAtMostItsBoundOfConnections(t *testing.T) {
	t.Parallel()

	reg := NewRegistry()

	cred, err := microvmegress.NewCredential()
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.Register(testNode, digestOf(t, cred), Rule{}); err != nil {
		t.Fatal(err)
	}

	var releases []func()

	for range maxConnsPerSession {
		a, _ := net.Pipe()

		_, release, err := reg.claim(cred, a, func() {})
		if err != nil {
			t.Fatal(err)
		}

		releases = append(releases, release)
	}

	extra, _ := net.Pipe()
	if _, _, err := reg.claim(cred, extra, func() {}); !errors.Is(err, errTooManyConns) {
		t.Errorf("a connection past the bound: %v, want errTooManyConns", err)
	}

	releases[0]()

	if _, _, err := reg.claim(cred, extra, func() {}); err != nil {
		t.Errorf("a connection once one was released: %v", err)
	}
}

// A RESPONSE READ TO ITS ORIGIN'S END ENDS THE BROWSER'S CONNECTION: a body with no length and no
// chunking reaches the browser whole, the response saying the connection closes, and it does.
func TestAResponseReadToItsOriginsEndEndsTheConnection(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.Close() })

	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()

		if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
			return
		}

		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\nthe whole body") //nolint:errcheck // the test reads what arrived
	}()

	port := itoa(uint16(l.Addr().(*net.TCPAddr).Port)) //nolint:errcheck // a port, of a TCP listener
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	c, br := r.open(r.session(Rule{Hosts: []string{"listed.example"}}))
	if _, err := io.WriteString(c, "GET http://listed.example:"+port+"/ HTTP/1.1\r\nHost: listed.example\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "the whole body" || !resp.Close {
		t.Errorf("a body read to its origin's end: %q, %v, closing %t", body, err, resp.Close)
	}

	if err := c.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := br.ReadByte(); err == nil {
		t.Error("the connection carried on after a body read to its origin's end")
	}
}
