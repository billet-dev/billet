package browsergateway

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// rawOrigin is an origin on the loopback that answers each connection's first request with what
// answer writes, recording each request's head and body; it answers its port.
func rawOrigin(t *testing.T, answer func(c net.Conn, q *http.Request, body string)) string {
	t.Helper()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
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

				q, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}

				b, _ := io.ReadAll(q.Body) //nolint:errcheck // what arrived is what the test judges
				answer(c, q, string(b))
			}()
		}
	}()

	return itoa(uint16(l.Addr().(*net.TCPAddr).Port)) //nolint:errcheck // a port, of a TCP listener
}

// exchange writes raw on c and reads one response, answering its status and body.
func exchange(t *testing.T, c net.Conn, br *bufio.Reader, raw string) (int, string) {
	t.Helper()

	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(c, raw); err != nil {
		return 0, ""
	}

	// READ AS AN ANSWER TO ITS OWN METHOD: a HEAD's carries its length and no body.
	method, _, _ := strings.Cut(raw, " ")

	resp, err := http.ReadResponse(br, &http.Request{Method: method})
	if err != nil {
		return 0, ""
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, ""
	}

	return resp.StatusCode, string(b)
}

// A HEAD PAST ITS BOUND ENDS ITS CONNECTION, EITHER WAY: a request's head longer than the gateway
// reads is never carried, and an origin's endless head is answered 502 at once, never held.
func TestAHeadPastItsBoundEndsItsConnection(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	reached, held := make(chan struct{}, 1), make(chan struct{})
	t.Cleanup(func() { close(held) })

	// AN ORIGIN THAT KEEPS ITS CONNECTION OPEN after its endless head: a gateway reading without a
	// bound would wait on it, never answer at once.
	port := rawOrigin(t, func(c net.Conn, _ *http.Request, _ string) {
		reached <- struct{}{}

		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nX-Endless: "+strings.Repeat("a", 200<<10)) //nolint:errcheck // the gateway reads what it may
		<-held
	})
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	cred := r.session(Rule{Hosts: []string{"listed.example"}})

	c, br := r.open(cred)
	if code, _ := exchange(t, c, br, "GET http://listed.example:"+port+"/ HTTP/1.1\r\nX-Long: "+strings.Repeat("b", 100<<10)+
		"\r\n\r\n"); code != 0 {
		t.Errorf("a request head past its bound was answered %d", code)
	}

	// A HEAD WELL WITHIN THE BOUND IS JUDGED AND CARRIED, its origin reached: the bound is no
	// smaller than a browser's heads need.
	c, br = r.open(cred)
	if code, _ := exchange(t, c, br, "GET http://listed.example:"+port+"/ HTTP/1.1\r\nX-Long: "+strings.Repeat("b", 32<<10)+
		"\r\n\r\n"); code != http.StatusBadGateway {
		t.Errorf("a 32 KiB request head: answered %d, want its origin's endless answer refused", code)
	}

	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Error("a 32 KiB request head never reached its origin")
	}

	select {
	case <-reached:
		t.Error("a request head past its bound reached its origin")
	default:
	}

	began := time.Now()

	c, br = r.open(cred)
	if code, _ := exchange(t, c, br, "GET http://listed.example:"+port+"/ HTTP/1.1\r\n\r\n"); code != http.StatusBadGateway ||
		time.Since(began) > 5*time.Second {
		t.Errorf("an origin's endless head: %d after %s, want 502 at once", code, time.Since(began))
	}
}

// AN INTERIM ANSWER IS PASSED OVER AND A SWITCH REFUSED: a 103 before the final answer reaches the
// browser as the final answer alone, and the connection carries the next request; a 101 a plain
// request never asked for is answered 502.
func TestAnInterimAnswerIsPassedOverAndASwitchRefused(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	port := rawOrigin(t, func(c net.Conn, q *http.Request, _ string) {
		if q.URL.Path == "/switch" {
			// A WELL-FORMED ANSWER AFTER IT, which a gateway taking the 101 as interim would carry.
			_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: x\r\nConnection: Upgrade\r\n\r\n"+ //nolint:errcheck // the test reads what arrived
				"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")

			return
		}

		_, _ = io.WriteString(c, "HTTP/1.1 103 Early Hints\r\nLink: </a>\r\n\r\nHTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok") //nolint:errcheck // as above
	})
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	cred := r.session(Rule{Hosts: []string{"listed.example"}})

	c, br := r.open(cred)

	for range 2 {
		if code, body := exchange(t, c, br, "GET http://listed.example:"+port+"/ HTTP/1.1\r\n\r\n"); code != http.StatusOK || body != "ok" {
			t.Fatalf("a final answer after a 103: %d %q", code, body)
		}
	}

	if code, _ := exchange(t, c, br, "GET http://listed.example:"+port+"/switch HTTP/1.1\r\n\r\n"); code != http.StatusBadGateway {
		t.Errorf("a 101 a plain request never asked for: %d, want 502", code)
	}
}

// waiting is a resolver that records what it is asked and answers only once its caller's context
// ends, saying it ended.
type waiting struct {
	mu    sync.Mutex
	asked []string
	ended chan struct{}
}

func (w *waiting) LookupNetIP(ctx context.Context, _, host string) ([]netip.Addr, error) {
	w.mu.Lock()
	w.asked = append(w.asked, host)
	w.mu.Unlock()

	<-ctx.Done()
	close(w.ended)

	return nil, ctx.Err()
}

// FORGETTING A SESSION ENDS WHAT ITS CONNECTION HAS UNDER WAY: a lookup in progress is cancelled
// and its connection ended at once, not at the lookup's own bound.
func TestForgettingASessionEndsWhatItHasUnderWay(t *testing.T) {
	t.Parallel()

	w := &waiting{ended: make(chan struct{})}
	r := newRigWith(t, w, nil)
	cred := r.session(Rule{})

	c, br := r.open(cred)
	if _, err := io.WriteString(c, "CONNECT slow.example:443 HTTP/1.1\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		w.mu.Lock()
		n := len(w.asked)
		w.mu.Unlock()

		if n > 0 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("the lookup was never asked")
		}
	}

	r.reg.Forget(testNode, digestOf(t, cred))

	select {
	case <-w.ended:
	case <-time.After(2 * time.Second):
		t.Error("the lookup under way was not cancelled")
	}

	if err := c.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := br.ReadByte(); err == nil {
		t.Error("a forgotten session's connection carried on")
	}
}

// THE GATEWAY'S END ENDS EVERY CONNECTION IT HOLDS: with a tunnel open, Serve returns at once.
func TestTheGatewaysEndEndsItsConnections(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	port := tlsOrigin(t, "listed.example")
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	cred := r.session(Rule{Hosts: []string{"listed.example"}})

	c, br := r.open(cred)
	if code := connect(t, c, br, "listed.example:"+itoa(port)); code != http.StatusOK || !echoes(c, br, "listed.example") {
		t.Fatalf("the tunnel: %d", code)
	}

	r.stop()

	select {
	case <-r.served:
	case <-time.After(5 * time.Second):
		t.Error("Serve did not return with a tunnel open")
	}
}

// A TUNNEL THAT CARRIES NOTHING FOR ITS BOUND ENDS: one that carried, then nothing, is closed.
func TestATunnelCarryingNothingEnds(t *testing.T) {
	t.Parallel()

	r := newRig(t, func(g *Gateway) { g.idle = 300 * time.Millisecond })
	port := tlsOrigin(t, "listed.example")
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	c, br := r.open(r.session(Rule{Hosts: []string{"listed.example"}}))
	if code := connect(t, c, br, "listed.example:"+itoa(port)); code != http.StatusOK || !echoes(c, br, "listed.example") {
		t.Fatalf("the tunnel: %d", code)
	}

	if err := c.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := br.ReadByte(); err == nil {
		t.Error("an idle tunnel carried a byte")
	} else if errors.Is(err, net.ErrClosed) || strings.Contains(err.Error(), "timeout") {
		t.Errorf("an idle tunnel was not ended by the gateway: %v", err)
	}
}

// recorded is a resolver that records what it is asked and answers from its names.
type recorded struct {
	mu    sync.Mutex
	asked []string
	names map[string][]netip.Addr
}

func (r *recorded) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	host, ok := strings.CutSuffix(host, ".")
	if !ok {
		return nil, errors.New("a name not fully qualified")
	}

	r.asked = append(r.asked, host)

	if a, ok := r.names[host]; ok {
		return a, nil
	}

	return nil, errors.New("no such host")
}

// AN UNLISTED NAME NEVER REACHES THE RESOLVER, AND WHAT THE DEPLOYMENT DENIES IS NEVER DIALLED:
// with the gateway's own admission rule over a deny prefix written in mapped form (New's is held
// below), a listed session's unlisted name is refused before it is asked of anyone; an open session's name resolving to a denied public address is refused
// with nothing dialled, and one resolving to a public address outside it is dialled at exactly that
// address.
func TestAnUnlistedNameIsNeverResolvedAndADeniedAddressNeverDialled(t *testing.T) {
	t.Parallel()

	res := &recorded{names: map[string][]netip.Addr{
		"denied.example":  {netip.MustParseAddr("1.1.1.1")},
		"allowed.example": {netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("8.8.8.8")},
	}}

	var (
		mu      sync.Mutex
		dialled []string
	)

	r := newRigWith(t, res, []netip.Prefix{netip.MustParsePrefix("::ffff:1.1.1.0/120")}, func(g *Gateway) {
		g.reachable = func(a netip.Addr) bool {
			return public(a) && !denied(a, unmapped([]netip.Prefix{netip.MustParsePrefix("::ffff:1.1.1.0/120")}))
		}
		g.dial = func(_ context.Context, address string) (net.Conn, error) {
			mu.Lock()
			dialled = append(dialled, address)
			mu.Unlock()

			return nil, errors.New("the test dials nothing")
		}
	})

	listed := r.session(Rule{Hosts: []string{"listed.example"}})

	c, br := r.open(listed)
	if code := connect(t, c, br, "unlisted.example:443"); code != http.StatusForbidden {
		t.Errorf("an unlisted name: %d, want 403", code)
	}

	open := r.session(Rule{})

	c, br = r.open(open)
	if code := connect(t, c, br, "denied.example:443"); code != http.StatusForbidden {
		t.Errorf("a denied address: %d, want 403", code)
	}

	c, br = r.open(open)
	if code := connect(t, c, br, "allowed.example:443"); code != http.StatusForbidden {
		t.Errorf("an address the test dials nothing for: %d, want 403", code)
	}

	res.mu.Lock()
	asked := strings.Join(res.asked, ",")
	res.mu.Unlock()

	mu.Lock()
	got := strings.Join(dialled, ",")
	mu.Unlock()

	if asked != "denied.example,allowed.example" || got != "8.8.8.8:443" {
		t.Errorf("the resolver was asked %q and the gateway dialled %q", asked, got)
	}
}

// THE GATEWAY'S OWN RULE IS THE ONE New BUILDS FROM ITS CONFIG: a deny prefix written in IPv6's
// mapped form holds an IPv4 address, and IPv6's ways to an IPv4 address are not public.
func TestTheGatewaysOwnRuleHoldsItsDenyAsWritten(t *testing.T) {
	t.Parallel()

	g, err := New(Config{Registry: NewRegistry(), Resolver: names{}, Deny: []netip.Prefix{netip.MustParsePrefix("::ffff:1.1.1.0/120")},
		Log: slogDiscard()})
	if err != nil {
		t.Fatal(err)
	}

	for a, want := range map[string]bool{"1.1.1.1": false, "8.8.8.8": true, "::1.1.1.1": false, "::ffff:0:808:808": false} {
		if got := g.reachable(netip.MustParseAddr(a)); got != want {
			t.Errorf("%s reachable %t, want %t", a, got, want)
		}
	}
}

// A PLAIN REQUEST'S BODY AND ITS NEIGHBOURS ARE CARRIED WHOLE: a POST's body and a chunked body
// reach the origin intact, a header the Connection header names does not, a HEAD's answer leaves
// the connection for the next request, and a CONNECT naming no port, or bytes that are not TLS on
// a listed tunnel, are refused.
func TestAPlainRequestsBodyAndItsNeighboursAreCarriedWhole(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	type seen struct {
		method, body, named string
	}

	got := make(chan seen, 8)
	port := rawOrigin(t, func(c net.Conn, q *http.Request, body string) {
		got <- seen{q.Method, body, q.Header.Get("X-Named")}

		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok") //nolint:errcheck // the test reads what arrived
	})
	tport := tlsOrigin(t, "listed.example")
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	cred := r.session(Rule{Hosts: []string{"listed.example"}})
	base := "http://listed.example:" + port + "/"

	c, br := r.open(cred)

	for _, raw := range []string{
		"POST " + base + " HTTP/1.1\r\nContent-Length: 5\r\nConnection: X-Named\r\nX-Named: secret\r\n\r\nhello",
		"POST " + base + " HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n2\r\nde\r\n0\r\n\r\n",
		"HEAD " + base + " HTTP/1.1\r\n\r\n",
		"GET " + base + " HTTP/1.1\r\n\r\n",
	} {
		if code, _ := exchange(t, c, br, raw); code != http.StatusOK {
			t.Fatalf("%q: %d", raw[:20], code)
		}
	}

	for i, want := range []seen{{"POST", "hello", ""}, {"POST", "abcde", ""}, {"HEAD", "", ""}, {"GET", "", ""}} {
		if s := <-got; s != want {
			t.Errorf("request %d reached its origin as %+v, want %+v", i, s, want)
		}
	}

	c, br = r.open(cred)
	if code := connect(t, c, br, "listed.example"); code != http.StatusForbidden {
		t.Errorf("a CONNECT naming no port: %d, want 403", code)
	}

	c, br = r.open(cred)
	if code := connect(t, c, br, "listed.example:"+itoa(tport)); code != http.StatusOK {
		t.Fatalf("a listed tunnel: %d", code)
	}

	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: listed.example\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	if err := c.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := br.ReadByte(); err == nil {
		t.Error("bytes that are not TLS on a listed tunnel were carried")
	}
}
