package browsergateway

import (
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// fakeDNS answers every A query for a name in answers with its address, and refuses the rest, on
// a UDP socket on the loopback.
func fakeDNS(t *testing.T, answers map[string]netip.Addr) netip.AddrPort {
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
	upstream := fakeDNS(t, map[string]netip.Addr{
		"listed.example": netip.MustParseAddr("127.0.0.1"), "other.example": netip.MustParseAddr("127.0.0.1"),
	})
	n := NewNodeInterceptor(slog.New(slog.DiscardHandler))
	n.public = func(a netip.Addr) bool { return a == netip.MustParseAddr("127.0.0.1") }

	serve := func(key string, hosts []string, refused []netip.Prefix) (string, func()) {
		t.Helper()

		l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		return l.Addr().String(), n.Serve(t.Context(), key, hosts, upstream, refused, portedListener{Listener: l, port: port})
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

	if c, err := (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), "tcp", a); err == nil {
		_ = c.Close()

		t.Error("a stopped guest's listener still takes connections")
	}
}

// AN INTERCEPTOR THAT CANNOT SERVE A GUEST CLOSES ITS LISTENER AT ONCE, so the guest's connections are
// refused rather than held unserved: a list the registry refuses.
func TestAnInterceptorThatCannotServeAGuestClosesItsListener(t *testing.T) {
	t.Parallel()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	stop := NewNodeInterceptor(nil).Serve(t.Context(), "guest", []string{"*.example.com"},
		netip.MustParseAddrPort("127.0.0.1:53"), nil, l)
	stop()

	c, err := (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), "tcp", l.Addr().String())
	if err == nil {
		_ = c.Close()

		t.Error("a guest the interceptor could not serve has its listener open")
	}

	if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("the refused guest's listener accepts: %v", err)
	}
}
