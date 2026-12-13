package browsergateway

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"syscall"
	"testing"
	"time"
)

// AN ADDRESS IS ONE SESSION'S AT A TIME (#1031): bound to a session, it is refused to another until
// that one unbinds it, never overwritten; bound again to its own, nothing changes; and only its own
// session unbinds it.
func TestAnAddressIsOneSessionsAtATime(t *testing.T) {
	t.Parallel()

	s := NewSources()
	a := netip.MustParseAddr("172.18.0.2")
	one, two := Digest{1}, Digest{2}

	if err := s.Bind(a, one); err != nil {
		t.Fatalf("bind a free address: %v", err)
	}

	if err := s.Bind(a, two); !errors.Is(err, ErrSourceHeld) {
		t.Errorf("bind an address another session holds: %v, want ErrSourceHeld", err)
	}

	if err := s.Bind(a, one); err != nil {
		t.Errorf("bind an address again to its own session: %v", err)
	}

	s.Unbind(a, two)

	if d, ok := s.of(a); !ok || d != one {
		t.Errorf("another session unbound an address: %v, %v", d, ok)
	}

	s.Unbind(a, one)

	if _, ok := s.of(a); ok {
		t.Error("an address its session unbound still names it")
	}

	if err := s.Bind(a, two); err != nil {
		t.Errorf("bind a freed address to another session: %v", err)
	}

	if err := s.Bind(netip.Addr{}, one); err == nil {
		t.Error("no address was bound")
	}
}

// A CONNECTION IS ITS SOURCE'S SESSION'S, JUDGED AS ANY SESSION'S (#1031): from an address naming no
// session it is answered nothing; from one bound to a listed session its listed name is tunnelled
// and an unlisted one refused 403; and forgetting the session ends what it holds and admits
// nothing after.
func TestAConnectionIsItsSourcesSessionsJudgedAsAny(t *testing.T) {
	t.Parallel()

	reg, sources := NewRegistry(), NewSources()
	resolved := names{}

	g, err := New(Config{Registry: reg, Resolver: resolved, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	g.reachable = func(a netip.Addr) bool { return a.Unmap() == netip.MustParseAddr("127.0.0.1") }

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)

	go func() { served <- g.ServeSources(ctx, l, sources) }()

	t.Cleanup(func() {
		cancel()
		<-served
	})

	port := tlsOrigin(t, "listed.example")
	resolved["listed.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	resolved["unlisted.example"] = []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	open := func() (net.Conn, *bufio.Reader) {
		t.Helper()

		c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = c.Close() })

		return c, bufio.NewReader(c)
	}

	authority := func(name string) string { return name + ":" + itoa(port) }

	// NO SESSION NAMED BY THIS ADDRESS: answered nothing.
	c, br := open()
	if got := connect(t, c, br, authority("listed.example")); got != 0 {
		t.Errorf("a connection from an address naming no session was answered %d", got)
	}

	d := Digest{9}
	if err := reg.Register("dev", d, Rule{Hosts: []string{"listed.example"}}); err != nil {
		t.Fatal(err)
	}

	if err := sources.Bind(netip.MustParseAddr("127.0.0.1"), d); err != nil {
		t.Fatal(err)
	}

	c, br = open()
	if got := connect(t, c, br, authority("listed.example")); got != 200 || !echoes(c, br, "listed.example") {
		t.Errorf("a listed name from a bound address answered %d", got)
	}

	c2, br2 := open()
	if got := connect(t, c2, br2, authority("unlisted.example")); got != 403 {
		t.Errorf("an unlisted name from a bound address answered %d, want 403", got)
	}

	// FORGOTTEN: what it held ends, and nothing after is admitted.
	held, heldBR := open()
	if got := connect(t, held, heldBR, authority("listed.example")); got != 200 {
		t.Fatalf("a second tunnel answered %d", got)
	}

	sources.Unbind(netip.MustParseAddr("127.0.0.1"), d)
	reg.Forget("dev", d)

	if err := held.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := heldBR.ReadByte(); errors.Is(err, os.ErrDeadlineExceeded) ||
		(!errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && !errors.Is(err, syscall.ECONNRESET)) {
		t.Errorf("a forgotten session's tunnel read %v, want it ended", err)
	}

	c3, br3 := open()
	if got := connect(t, c3, br3, authority("listed.example")); got != 0 {
		t.Errorf("a forgotten session's address was answered %d", got)
	}
}

// WHAT THE HOST HOLDS IS NO DESTINATION (#1031): an address Held answers is refused, a public one
// otherwise admitted, and with no Held every public one is.
func TestWhatTheHostHoldsIsNoDestination(t *testing.T) {
	t.Parallel()

	held := netip.MustParseAddr("9.9.9.10")

	g, err := New(Config{Registry: NewRegistry(), Resolver: names{}, Log: slog.New(slog.DiscardHandler),
		Held: func(a netip.Addr) bool { return a == held }})
	if err != nil {
		t.Fatal(err)
	}

	if g.reachable(held) {
		t.Error("an address the host holds is reachable")
	}

	if g.reachable(netip.MustParseAddr("::ffff:9.9.9.10")) {
		t.Error("an address the host holds, mapped, is reachable")
	}

	if !g.reachable(netip.MustParseAddr("9.9.9.9")) {
		t.Error("a public address the host does not hold is refused")
	}

	open, err := New(Config{Registry: NewRegistry(), Resolver: names{}, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	if !open.reachable(held) {
		t.Error("with no Held, a public address is refused")
	}
}
