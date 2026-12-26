package efstunnel

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// listenTest is a loopback listener closed with the test.
func listenTest(t *testing.T) net.Listener {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	return ln
}

// A LISTENER CARRIED TAKES THE PLACE OF THE ONE BEFORE IT: a guest restored afresh in a
// namespace of its own hands its tunnel that namespace's listener, the old one is closed,
// and the new one carries the home.
func TestACarriedListenerReplacesTheOneBefore(t *testing.T) {
	t.Parallel()

	m := newMountTarget(t, identity().ServerName())
	tun := testTunnel(t, m, false)

	first, second := listenTest(t), listenTest(t)

	if err := tun.Carry(t.Context(), first); err != nil {
		t.Fatalf("Carry the first: %v", err)
	}

	// A CONNECTION THE FIRST CARRIES, held open across the replacement.
	held, err := dialTest(t, first.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()

	reader := bufio.NewReader(held)

	if _, err := held.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}

	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatalf("the first listener carried nothing: %v", err)
	}

	if !tun.Carrying(first) {
		t.Error("the tunnel does not say it carries the listener it was handed")
	}

	if err := tun.Carry(t.Context(), second); err != nil {
		t.Fatalf("Carry the second: %v", err)
	}

	if tun.Carrying(first) || !tun.Carrying(second) {
		t.Errorf("after the replacement the tunnel carries the first %v and the second %v", tun.Carrying(first),
			tun.Carrying(second))
	}

	if _, err := dialTest(t, first.Addr().String()); err == nil {
		t.Error("the replaced listener still accepts")
	}

	// WHAT THE REPLACED LISTENER ADMITTED IS ENDED WITH IT, by the replacement and never by
	// the read's own deadline.
	if _, err := reader.ReadByte(); err == nil {
		t.Error("a connection the replaced listener admitted is still carried")
	} else if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		t.Errorf("a connection the replaced listener admitted was still open when its read gave up: %v", err)
	}

	if got := roundTrip(t, second.Addr().String()); got == "" {
		t.Error("the listener that replaced it carries nothing")
	}

	// THE TUNNEL HOLDS THE LISTENER THAT REPLACED THE OTHER, so its close ends it.
	if err := tun.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := dialTest(t, second.Addr().String()); err == nil {
		t.Error("the tunnel's close left the listener it carried open")
	}
}

// A CLOSED TUNNEL CARRIES NOTHING: Carry answers ErrClosed and closes what it was handed,
// so a home let go of is never served again by a stale tunnel.
func TestAClosedTunnelCarriesNothing(t *testing.T) {
	t.Parallel()

	m := newMountTarget(t, identity().ServerName())
	tun := testTunnel(t, m, false)

	if err := tun.Close(); err != nil {
		t.Fatal(err)
	}

	ln := listenTest(t)

	if err := tun.Carry(t.Context(), ln); !errors.Is(err, ErrClosed) {
		t.Fatalf("Carry on a closed tunnel = %v, want ErrClosed", err)
	}

	if _, err := dialTest(t, ln.Addr().String()); err == nil {
		t.Error("a closed tunnel left the listener it refused open")
	}
}

// flakyListener fails its first accepts with a refusal of the moment, as a process out of
// descriptors is, before it accepts from the listener under it.
type flakyListener struct {
	net.Listener

	mu    sync.Mutex
	fails int
}

func (f *flakyListener) Accept() (net.Conn, error) {
	f.mu.Lock()
	if f.fails > 0 {
		f.fails--
		f.mu.Unlock()

		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: syscall.EMFILE}
	}
	f.mu.Unlock()

	return f.Listener.Accept()
}

// A REFUSAL OF THE MOMENT IS ASKED AGAIN, NOT THE TUNNEL'S END: the guest's mount waits on
// the tunnel, and a tunnel that stopped accepting would hang it until its node restarted.
func TestAnAcceptRefusedForAMomentIsAskedAgain(t *testing.T) {
	t.Parallel()

	m := newMountTarget(t, identity().ServerName())
	tun := testTunnel(t, m, false)

	ln := &flakyListener{Listener: listenTest(t), fails: 3}

	if err := tun.Carry(t.Context(), ln); err != nil {
		t.Fatalf("Carry: %v", err)
	}

	if got := roundTrip(t, ln.Addr().String()); got == "" {
		t.Error("a tunnel whose accepts failed for a moment carries nothing after")
	}
}

// A LISTENER LOST UNDER THE TUNNEL ENDS THE DIALS ITS CONNECTIONS ARE MAKING, before
// their bound, while the tunnel itself stays open for the next; and so does one it drops.
func TestALostListenerEndsTheDialsItAdmitted(t *testing.T) {
	t.Parallel()

	for name, lose := range map[string]func(*Tunnel, net.Listener){
		"closed by another": func(_ *Tunnel, ln net.Listener) { _ = ln.Close() },
		"dropped":           func(tun *Tunnel, ln net.Listener) { tun.Drop(ln) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			endsItsDials(t, lose)
		})
	}
}

// endsItsDials fails t unless lose, which loses a tunnel's listener, ends the dial a
// connection it admitted is making.
func endsItsDials(t *testing.T, lose func(*Tunnel, net.Listener)) {
	t.Helper()

	dialing := make(chan struct{}, 1)
	cancelled := make(chan struct{}, 1)

	tun, err := New(identity(), []netip.Addr{netip.MustParseAddr("10.2.1.10")},
		WithDialer(func(ctx context.Context, _, _ string) (net.Conn, error) {
			dialing <- struct{}{}
			<-ctx.Done()
			cancelled <- struct{}{}

			return nil, ctx.Err()
		}))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = tun.Close() })

	tun.reserved = func(net.Addr) bool { return true }

	ln := listenTest(t)

	if err := tun.Carry(t.Context(), ln); err != nil {
		t.Fatalf("Carry: %v", err)
	}

	c, err := dialTest(t, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	select {
	case <-dialing:
	case <-time.After(5 * time.Second):
		t.Fatal("the guest's connection was never dialled onward")
	}

	lose(tun, ln)

	select {
	case <-cancelled:
	case <-time.After(dialBound / 2):
		t.Fatal("the dial a lost listener's connection was making went on")
	}

	if err := tun.Carry(t.Context(), listenTest(t)); err != nil {
		t.Errorf("the tunnel was closed with its listener: %v", err)
	}
}

// A LISTENER CLOSED UNDER THE TUNNEL BY ANOTHER LEAVES IT HOLDING NONE: the next Carry is
// taken, and Serve answers why its listener ended.
func TestAListenerClosedByAnotherLeavesTheTunnelFree(t *testing.T) {
	t.Parallel()

	m := newMountTarget(t, identity().ServerName())
	tun := testTunnel(t, m, false)

	first := listenTest(t)
	served := make(chan error, 1)

	go func() { served <- tun.Serve(context.WithoutCancel(t.Context()), first) }()

	// SERVING BEFORE IT IS CLOSED, which a connection carried and held open proves.
	held, err := dialTest(t, first.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()

	reader := bufio.NewReader(held)

	if _, err := held.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}

	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatalf("the listener carried nothing: %v", err)
	}

	_ = first.Close()

	select {
	case err := <-served:
		if err == nil || errors.Is(err, ErrClosed) || errors.Is(err, errReplaced) {
			t.Errorf("Serve of a listener closed by another = %v, want its accept's error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return once its listener was closed")
	}

	// WHAT THE LOST LISTENER ADMITTED IS ENDED WITH IT, never by the read's own deadline.
	if _, err := reader.ReadByte(); err == nil {
		t.Error("a connection the lost listener admitted is still carried")
	} else if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		t.Errorf("a connection the lost listener admitted was still open when its read gave up: %v", err)
	}

	second := listenTest(t)

	if err := tun.Carry(t.Context(), second); err != nil {
		t.Fatalf("Carry after the listener was closed: %v", err)
	}

	if got := roundTrip(t, second.Addr().String()); got == "" {
		t.Error("the next listener carries nothing")
	}
}

// A LISTENER DROPPED IS CLOSED AND WHAT IT ADMITTED ENDED BEFORE Drop RETURNS (#1275), the
// connection to the mount target with it; the tunnel stays open for the next, and dropping
// one that was replaced leaves its successor carried.
func TestADroppedListenerCarriesNothingOnceDropReturns(t *testing.T) {
	t.Parallel()

	m := newMountTarget(t, identity().ServerName())
	tun := testTunnel(t, m, false)
	first := listenTest(t)

	if err := tun.Carry(t.Context(), first); err != nil {
		t.Fatalf("Carry: %v", err)
	}

	held, err := dialTest(t, first.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()

	reader := bufio.NewReader(held)

	if _, err := held.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}

	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatalf("the listener carried nothing: %v", err)
	}

	tun.mu.Lock()
	carried := make([]net.Conn, 0, len(tun.conns))

	for c := range tun.conns {
		carried = append(carried, c)
	}
	tun.mu.Unlock()

	if len(carried) != 2 {
		t.Fatalf("the tunnel holds %d connections for one guest's, want its own and the mount target's", len(carried))
	}

	tun.Drop(first)

	// EACH END CLOSED NOW, by its own state: a closed connection refuses a deadline.
	for _, c := range carried {
		if err := c.SetDeadline(time.Time{}); !errors.Is(err, net.ErrClosed) {
			t.Errorf("a connection the dropped listener admitted is open once Drop returned: %v", err)
		}
	}

	if tun.Carrying(first) {
		t.Error("the tunnel says it carries the listener it dropped")
	}

	if tcp, ok := first.(*net.TCPListener); !ok || !errors.Is(tcp.SetDeadline(time.Time{}), net.ErrClosed) {
		t.Error("the dropped listener is open once Drop returned")
	}

	second := listenTest(t)

	if err := tun.Carry(t.Context(), second); err != nil {
		t.Fatalf("Carry after a drop: %v", err)
	}

	tun.Drop(first)
	tun.Drop(nil)

	if got := roundTrip(t, second.Addr().String()); got == "" || !tun.Carrying(second) {
		t.Error("dropping a listener already replaced took its successor's place")
	}
}

// stuckConn is a connection whose peer, once stuck, takes nothing more: a write waits for
// its deadline or its close.
type stuckConn struct {
	net.Conn

	stuck    *atomic.Bool
	deadline atomic.Int64
	once     sync.Once
	closed   chan struct{}
}

func (c *stuckConn) SetWriteDeadline(at time.Time) error {
	c.deadline.Store(at.UnixNano())

	return c.Conn.SetWriteDeadline(at)
}

func (c *stuckConn) Write(b []byte) (int, error) {
	if !c.stuck.Load() {
		return c.Conn.Write(b)
	}

	select {
	case <-c.closed:
		return 0, net.ErrClosed
	case <-time.After(time.Until(time.Unix(0, c.deadline.Load()))):
		return 0, os.ErrDeadlineExceeded
	}
}

func (c *stuckConn) Close() error {
	c.once.Do(func() { close(c.closed) })

	return c.Conn.Close()
}

// A MOUNT TARGET THAT TAKES NOTHING HOLDS NO DROP: TLS's own close would wait 5 s for it to
// take its goodbye, and a drop is made under the lease's lock.
func TestADropWaitsOnNoMountTarget(t *testing.T) {
	t.Parallel()

	m := newMountTarget(t, identity().ServerName())
	tun := testTunnel(t, m, false)
	stuck := &atomic.Bool{}
	dial := tun.dial
	tun.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}

		return &stuckConn{Conn: c, stuck: stuck, closed: make(chan struct{})}, nil
	}

	ln := listenTest(t)

	if err := tun.Carry(t.Context(), ln); err != nil {
		t.Fatalf("Carry: %v", err)
	}

	held, err := dialTest(t, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()

	if _, err := held.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}

	if _, err := bufio.NewReader(held).ReadString('\n'); err != nil {
		t.Fatalf("the listener carried nothing: %v", err)
	}

	stuck.Store(true)

	began := time.Now()

	tun.Drop(ln)

	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("a drop took %s behind a mount target that takes nothing", took)
	}
}
