package browsergateway

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// fakeDNS answers every A query for a name in answers with its address, and refuses the rest, on
// a UDP socket on the loopback, recording each question's type in types when it is given.
func fakeDNS(t *testing.T, answers map[string]netip.Addr, types ...*askedTypes) netip.AddrPort {
	t.Helper()

	pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = pc.Close() })

	go func() {
		buf := make([]byte, 512)

		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}

			var p dnsmessage.Parser

			h, err := p.Start(buf[:n])
			if err != nil {
				continue
			}

			q, err := p.Question()
			if err != nil {
				continue
			}

			for _, at := range types {
				at.add(q.Type)
			}

			b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: h.ID, Response: true, RCode: dnsmessage.RCodeNameError})
			name := q.Name.String()
			addr, ok := answers[name[:len(name)-1]]

			if ok {
				b = dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: h.ID, Response: true})
			}

			_ = b.StartQuestions() //nolint:errcheck // a test resolver's answer
			_ = b.Question(q)      //nolint:errcheck // a test resolver's answer

			if ok && q.Type == dnsmessage.TypeA {
				_ = b.StartAnswers()                                                                          //nolint:errcheck // a test resolver's answer
				_ = b.AResource(dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, TTL: 1}, //nolint:errcheck // a test resolver's answer
					dnsmessage.AResource{A: addr.As4()})
			}

			msg, err := b.Finish()
			if err == nil {
				_, _ = pc.WriteTo(msg, from) //nolint:errcheck // a client that left fails for itself
			}
		}
	}()

	return netip.MustParseAddrPort(pc.LocalAddr().String())
}

// A NODE'S INTERCEPTOR HOLDS EACH GUEST TO ITS OWN LIST, AND ITS STOP ENDS WHAT IT HOLDS (#1641): a
// guest's listed name is carried and an unlisted one on the same address is not, each name resolved
// by the guest's own upstream; what the guest is refused is refused though its list names it; a
// second guest is held to its own list alone; and a stop ends a tunnel it held, closes its listener
// and returns, and asked twice does nothing more.
func TestANodesInterceptorHoldsEachGuestToItsOwnList(t *testing.T) {
	t.Parallel()

	port := tlsOrigin(t, "listed.example")
	types := &askedTypes{}
	upstream := fakeDNS(t, map[string]netip.Addr{
		"listed.example": netip.MustParseAddr("127.0.0.1"), "other.example": netip.MustParseAddr("127.0.0.1"),
	}, types)
	n := NewNodeInterceptor(slog.New(slog.DiscardHandler))
	n.public = func(a netip.Addr) bool { return a == netip.MustParseAddr("127.0.0.1") }

	// EACH GUEST'S LISTENER KEPT, so its close is asked of the listener itself, never of its port,
	// which a parallel test may have bound once it was freed (#2262).
	listeners := map[string]*net.TCPListener{}

	serve := func(key string, hosts []string, refused []netip.Prefix) (string, func()) {
		t.Helper()

		l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		listeners[key] = l.(*net.TCPListener) //nolint:errcheck // a TCP listen answers a *net.TCPListener

		refuses := func(a netip.Addr) bool {
			for _, p := range refused {
				if p.Contains(a) {
					return true
				}
			}

			return false
		}

		return l.Addr().String(), n.Serve(t.Context(), key, hosts, upstream, refuses, portedListener{Listener: l, port: port})
	}

	reach := func(addr, name string) (*tls.Conn, bool) {
		t.Helper()

		c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = c.Close() })

		tc := tls.Client(c, &tls.Config{ServerName: name, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12})

		return tc, echoesOn(tc)
	}

	a, stopA := serve("guest-a", []string{"listed.example"}, nil)
	b, stopB := serve("guest-b", []string{"other.example"}, nil)
	refused, stopRefused := serve("guest-refused", []string{"listed.example"},
		[]netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")})

	defer stopB()
	defer stopRefused()

	held, ok := reach(a, "listed.example")
	if !ok {
		t.Fatal("a guest's listed name was not carried")
	}

	// ITS NAMES ASKED FOR IPv4 ALONE, a node's sessions having no IPv6.
	if got := types.got(); len(got) == 0 || slices.ContainsFunc(got, func(q dnsmessage.Type) bool { return q != dnsmessage.TypeA }) {
		t.Errorf("a node's gateway asked its upstream for %v, want A alone", got)
	}

	if _, ok := reach(a, "other.example"); ok {
		t.Error("a guest's unlisted name, on its listed name's own address, was carried")
	}

	if _, ok := reach(b, "listed.example"); ok {
		t.Error("a second guest was carried to the first guest's listed name")
	}

	if _, ok := reach(b, "other.example"); !ok {
		t.Error("a second guest's own listed name was not carried")
	}

	if _, ok := reach(refused, "listed.example"); ok {
		t.Error("a guest was carried to an address its refusals name, though its list names the host")
	}

	stopA()
	stopA()

	// THE TUNNEL IT HELD ENDS, and its listener takes no more.
	if err := held.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := held.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("a stopped guest's tunnel read %v, want it ended", err)
	}

	// ITS LISTENER CLOSED: asked of the listener, a closed one answers at once, an open one only at
	// its deadline.
	l := listeners["guest-a"]

	err := l.SetDeadline(time.Now().Add(time.Second))
	if err == nil {
		var c net.Conn

		if c, err = l.Accept(); err == nil {
			_ = c.Close()
		}
	}

	if !errors.Is(err, net.ErrClosed) {
		t.Errorf("a stopped guest's listener answered %v, want it closed", err)
	}
}

// AN INTERCEPTOR THAT CANNOT SERVE A GUEST CLOSES ITS LISTENER AT ONCE, before anything stops it, so
// the guest's connections are refused rather than held unserved: a list the registry refuses.
func TestAnInterceptorThatCannotServeAGuestClosesItsListener(t *testing.T) {
	t.Parallel()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	stop := NewNodeInterceptor(nil).Serve(t.Context(), "guest", []string{"*.example.com"},
		netip.MustParseAddrPort("127.0.0.1:53"), nil, l)
	defer stop()

	// A BOUND ON THE WAIT, so a listener left open fails rather than hangs.
	tl, ok := l.(*net.TCPListener)
	if !ok {
		t.Fatal("the test's listener is no TCP listener")
	}

	if err := tl.SetDeadline(time.Now().Add(2 * time.Second)); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}

	if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("a guest the interceptor could not serve has its listener open: %v", err)
	}
}

// A NODE'S GATEWAY RESOLVES AND REACHES IPv4 ALONE, AND NO MAIL (#1641): it asks for a name's IPv4
// addresses alone, never reaches an IPv6 one, and an intercepted connection to port 25 is answered
// nothing.
func TestANodesGatewayResolvesAndReachesIPv4Alone(t *testing.T) {
	t.Parallel()

	asked := &askedNetworks{}

	g, err := New(Config{Registry: NewRegistry(), Resolver: asked, IPv4Only: true, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	if g.reachable(netip.MustParseAddr("2606:4700::1111")) {
		t.Error("an IPv4-only gateway reaches a public IPv6 address")
	}

	if !g.reachable(netip.MustParseAddr("9.9.9.9")) {
		t.Error("an IPv4-only gateway refuses a public IPv4 address")
	}

	_, _ = g.judge(t.Context(), target{host: "listed.example", port: 443}, Rule{Hosts: []string{"listed.example"}}) //nolint:errcheck // what it asked is the test's

	if got := asked.got(); len(got) != 1 || got[0] != "ip4" {
		t.Errorf("an IPv4-only gateway asked its resolver for %v, want ip4 alone", got)
	}

	r := newInterceptRig(t, []string{"listed.example"}, 25)
	r.resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	c := r.open()

	if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	// A REQUEST THE GATEWAY WOULD OTHERWISE ANSWER, its dial refused with a 403.
	if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: listed.example\r\n\r\n")); err != nil {
		return
	}

	if n, _ := c.Read(make([]byte, 1)); n != 0 { //nolint:errcheck // what it read is the test's
		t.Error("an intercepted connection to port 25 was answered")
	}
}

// askedNetworks is a resolver recording which networks it was asked for, answering nothing.
type askedNetworks struct {
	mu       sync.Mutex
	networks []string
}

func (a *askedNetworks) LookupNetIP(_ context.Context, network, _ string) ([]netip.Addr, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.networks = append(a.networks, network)

	return nil, errors.New("no such host")
}

func (a *askedNetworks) got() []string {
	a.mu.Lock()
	defer a.mu.Unlock()

	return slices.Clone(a.networks)
}

// askedTypes is the question types a resolver was asked.
type askedTypes struct {
	mu    sync.Mutex
	types []dnsmessage.Type
}

func (a *askedTypes) add(q dnsmessage.Type) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.types = append(a.types, q)
}

func (a *askedTypes) got() []dnsmessage.Type {
	a.mu.Lock()
	defer a.mu.Unlock()

	return slices.Clone(a.types)
}

// A NODE'S INTERCEPTOR SERVES NO GUEST WITHOUT A LIST (#1641): an empty rule would be every public
// host, so its listener is closed at once.
func TestANodesInterceptorServesNoGuestWithoutAList(t *testing.T) {
	t.Parallel()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	stop := NewNodeInterceptor(nil).Serve(t.Context(), "guest", nil, netip.MustParseAddrPort("127.0.0.1:53"), nil, l)
	defer stop()

	// A BOUND ON THE WAIT, so a listener left open fails rather than hangs.
	tl, ok := l.(*net.TCPListener)
	if !ok {
		t.Fatal("the test's listener is no TCP listener")
	}

	if err := tl.SetDeadline(time.Now().Add(2 * time.Second)); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}

	if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("a guest with no list has its listener open: %v", err)
	}
}
