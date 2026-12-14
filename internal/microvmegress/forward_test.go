package microvmegress

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// gatewayMode is how the stand-in gateway answers what follows a connection's preamble.
type gatewayMode int

const (
	// whole answers what it read only once its client has hung up its side.
	whole gatewayMode = iota
	// echo answers each byte as it reads it.
	echo
	// silent reads to whatever end it is given and says nothing until the test ends.
	silent
	// ticking writes a byte every tick and reads nothing.
	ticking
)

const tick = 20 * time.Millisecond

// gateway is a stand-in for the deployment's gateway: it reads each connection's preamble, says
// which credential it named, and answers by its mode. It answers the dialer that reaches it.
func gateway(t *testing.T, mode gatewayMode) (Dialer, <-chan Credential, net.Listener) {
	t.Helper()

	l := loopback(t)
	named := make(chan Credential, 64)

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}

			go func() {
				defer func() { _ = c.Close() }()

				_ = c.SetReadDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck // a slow preamble fails below

				cred, err := ReadPreamble(c)
				if err != nil {
					return
				}

				named <- cred

				_ = c.SetReadDeadline(time.Time{}) //nolint:errcheck // what follows has no bound of the stand-in's

				switch mode {
				case whole:
					if got, err := io.ReadAll(c); err == nil {
						_, _ = c.Write(got) //nolint:errcheck // the test reads what arrived
					}
				case echo:
					_, _ = io.Copy(c, c) //nolint:errcheck // the echo ends with its client
				case silent:
					_, _ = io.Copy(io.Discard, c) //nolint:errcheck // it reads to whatever end it is given
					<-t.Context().Done()
				case ticking:
					for t.Context().Err() == nil {
						if _, err := c.Write([]byte{'t'}); err != nil {
							return
						}

						time.Sleep(tick)
					}
				}
			}()
		}
	}()

	dial := func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", l.Addr().String())
	}

	return dial, named, l
}

func loopback(t *testing.T) net.Listener {
	t.Helper()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.Close() })

	return l
}

// forwarding serves a forwarder on a listener of its own with b's bounds, naming cred; it
// answers the forwarder's address, a cancel and its answer when it ends.
func forwarding(t *testing.T, l net.Listener, dial Dialer, cred Credential, b bounds) (string, context.CancelFunc, <-chan error) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	ended := make(chan error, 1)

	go func() { ended <- serve(ctx, l, dial, cred, slog.New(slog.DiscardHandler), b) }()

	return l.Addr().String(), cancel, ended
}

var roomy = bounds{limit: 4, dial: 5 * time.Second, idle: time.Minute}

func dialFwd(t *testing.T, addr string) *net.TCPConn {
	t.Helper()

	c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}

	tc, ok := c.(*net.TCPConn)
	if !ok {
		t.Fatalf("a TCP connection is %T", c)
	}

	t.Cleanup(func() { _ = tc.Close() })

	return tc
}

func echoed(c net.Conn) bool {
	if _, err := c.Write([]byte("x")); err != nil {
		return false
	}

	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck // a read past it answers false

	one := make([]byte, 1)
	_, err := io.ReadFull(c, one)

	return err == nil && one[0] == 'x'
}

// closedByTheForwarder is whether c's next read says its far end closed it: an end, or a reset
// of what it was sent and never read.
func closedByTheForwarder(t *testing.T, c net.Conn) bool {
	t.Helper()

	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck // a read past it answers false

	_, err := c.Read(make([]byte, 1))

	return errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET)
}

func waitEnded(t *testing.T, ended <-chan error) error {
	t.Helper()

	select {
	case err := <-ended:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the forwarder did not end")

		return nil
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()

	for deadline := time.Now().Add(10 * time.Second); !ok(); {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}

		time.Sleep(tick)
	}
}

// EACH CONNECTION OPENS WITH THE PREAMBLE AND CARRIES THE REST UNREAD: the gateway learns the
// session's credential before a byte of the browser's, what the browser sent arrives exactly
// (a credential of its own among it, which the forwarder neither reads nor removes), and a half
// close is carried, so the gateway's answer, written only after it, still arrives.
func TestEachConnectionOpensWithThePreambleAndCarriesTheRestUnread(t *testing.T) {
	t.Parallel()

	cred := marked(t)
	dial, named, _ := gateway(t, whole)
	addr, _, _ := forwarding(t, loopback(t), dial, cred, roomy)
	c := dialFwd(t, addr)

	sent := []byte("GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nProxy-Authorization: Basic eDp5\r\n\r\n\x00\xff")
	if _, err := c.Write(sent); err != nil {
		t.Fatal(err)
	}

	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}

	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck // a read past it fails below

	if got, err := io.ReadAll(c); err != nil || !bytes.Equal(got, sent) {
		t.Errorf("through the forwarder: %q, %v; want %q", got, err, sent)
	}

	select {
	case got := <-named:
		if !got.Equal(cred) {
			t.Error("the gateway was named another credential")
		}
	default:
		t.Error("the gateway was named no credential")
	}
}

// THE FORWARDER'S END CLOSES WHAT IT CARRIES, and answers nil.
func TestTheForwardersEndClosesWhatItCarries(t *testing.T) {
	t.Parallel()

	dial, _, _ := gateway(t, echo)
	addr, cancel, ended := forwarding(t, loopback(t), dial, marked(t), roomy)

	held := dialFwd(t, addr)
	if !echoed(held) {
		t.Fatal("a carried connection did not echo")
	}

	cancel()

	if err := waitEnded(t, ended); err != nil {
		t.Errorf("the forwarder ended with %v", err)
	}

	if !closedByTheForwarder(t, held) {
		t.Error("a carried connection was left open when the forwarder ended")
	}
}

// ONE PAST THE FORWARDER'S LIMIT IS CLOSED AT ONCE, and it carries on once a slot is given back.
func TestOnePastTheLimitIsClosedAndTheForwarderCarriesOn(t *testing.T) {
	t.Parallel()

	dial, _, _ := gateway(t, echo)
	one := roomy
	one.limit = 1
	addr, _, _ := forwarding(t, loopback(t), dial, marked(t), one)

	held := dialFwd(t, addr)
	if !echoed(held) {
		t.Fatal("the first connection did not echo")
	}

	if past := dialFwd(t, addr); !closedByTheForwarder(t, past) {
		t.Error("a connection past the limit was not closed")
	}

	_ = held.Close()

	eventually(t, "the forwarder carried nothing once its one connection ended", func() bool {
		return echoed(dialFwd(t, addr))
	})
}

// A CONNECTION THE GATEWAY DOES NOT TAKE IS CLOSED.
func TestAConnectionTheGatewayDoesNotTakeIsClosed(t *testing.T) {
	t.Parallel()

	dial, _, gw := gateway(t, echo)
	_ = gw.Close()

	addr, _, _ := forwarding(t, loopback(t), dial, marked(t), roomy)

	if orphan := dialFwd(t, addr); !closedByTheForwarder(t, orphan) {
		t.Error("a connection the gateway cannot take was not closed")
	}
}

// A RESET ENDS THE CONNECTION, never carried as a clean end: a gateway that says nothing back
// would otherwise hold its slot.
func TestAResetEndsTheConnectionWhateverTheGatewaySays(t *testing.T) {
	t.Parallel()

	dial, named, _ := gateway(t, silent)
	one := roomy
	one.limit = 1
	addr, _, _ := forwarding(t, loopback(t), dial, marked(t), one)

	reset := dialFwd(t, addr)

	select {
	case <-named:
	case <-time.After(10 * time.Second):
		t.Fatal("the gateway never took the first connection")
	}

	if err := reset.SetLinger(0); err != nil {
		t.Fatal(err)
	}

	_ = reset.Close()

	// ITS SLOT GIVEN BACK, a connection after it reaches the gateway.
	eventually(t, "a reset connection's slot was held by its silent gateway", func() bool {
		c := dialFwd(t, addr)

		select {
		case <-named:
			return true
		case <-time.After(5 * tick):
			_ = c.Close()

			return false
		}
	})
}

// A CONNECTION THAT CARRIES NOTHING EITHER WAY FOR ITS IDLE BOUND IS ENDED; one that carries
// something one way is not, whatever the other way's silence.
func TestAnIdleConnectionIsEndedAndABusyOneIsNot(t *testing.T) {
	t.Parallel()

	short := roomy
	short.idle = time.Second

	silentDial, _, _ := gateway(t, silent)
	addr, _, _ := forwarding(t, loopback(t), silentDial, marked(t), short)

	start := time.Now()

	if idle := dialFwd(t, addr); !closedByTheForwarder(t, idle) {
		t.Error("a connection that carried nothing was not ended")
	}

	if took := time.Since(start); took < short.idle || took > short.idle+2*time.Second {
		t.Errorf("an idle connection was ended after %s, not at its bound", took)
	}

	tickingDial, _, _ := gateway(t, ticking)
	busyAddr, _, _ := forwarding(t, loopback(t), tickingDial, marked(t), short)
	busy := dialFwd(t, busyAddr)

	// THREE TIMES THE BOUND, the browser's side saying nothing all along.
	want := int(3 * short.idle / tick / 4)
	got := 0
	buf := make([]byte, 64)

	for deadline := time.Now().Add(3 * short.idle); time.Now().Before(deadline); {
		_ = busy.SetReadDeadline(deadline) //nolint:errcheck // a read past it ends the loop

		n, err := busy.Read(buf)
		got += n

		if err != nil && !errors.Is(err, syscall.ETIMEDOUT) && !isTimeout(err) {
			t.Fatalf("a connection busy one way was ended after %d bytes: %v", got, err)
		}
	}

	if got < want {
		t.Errorf("a connection busy one way carried %d bytes in three idle bounds, want at least %d", got, want)
	}
}

func isTimeout(err error) bool {
	var ne net.Error

	return errors.As(err, &ne) && ne.Timeout()
}

// failingListener is a listener whose next Accept fails once, as one out of descriptors does,
// once fail is closed; it records when it failed and when it next took a connection.
type failingListener struct {
	net.Listener
	fail chan struct{}

	mu       sync.Mutex
	failedAt time.Time
	tookAt   time.Time
}

var errOutOfDescriptors = &net.OpError{Op: "accept", Net: "tcp", Err: syscall.EMFILE}

func (f *failingListener) Accept() (net.Conn, error) {
	select {
	case <-f.fail:
		f.fail = nil

		f.mu.Lock()
		f.failedAt = time.Now()
		f.mu.Unlock()

		return nil, errOutOfDescriptors
	default:
	}

	c, err := f.Listener.Accept()

	f.mu.Lock()
	if !f.failedAt.IsZero() && f.tookAt.IsZero() {
		f.tookAt = time.Now()
	}
	f.mu.Unlock()

	return c, err
}

// AN ACCEPT THAT FAILS IS TRIED AGAIN A SECOND LATER: what the forwarder carries is left carried,
// and the next connection is taken only after the wait, never at once.
func TestAnAcceptThatFailsIsTriedAgain(t *testing.T) {
	t.Parallel()

	dial, _, _ := gateway(t, echo)
	fail := make(chan struct{})
	l := &failingListener{Listener: loopback(t), fail: fail}
	addr, cancel, ended := forwarding(t, l, dial, marked(t), roomy)

	held := dialFwd(t, addr)
	if !echoed(held) {
		t.Fatal("a carried connection did not echo")
	}

	// WHICHEVER ACCEPT COMES NEXT FAILS, the one already waiting or the one after it: two more
	// connections are carried either way, the later only once the failure has been waited out.
	close(fail)

	for range 2 {
		if !echoed(dialFwd(t, addr)) {
			t.Fatal("the forwarder carried nothing after an Accept that failed")
		}
	}

	l.mu.Lock()
	failedAt, tookAt := l.failedAt, l.tookAt
	l.mu.Unlock()

	if failedAt.IsZero() || tookAt.IsZero() {
		t.Fatalf("no Accept failed (%v) or none took a connection after it (%v)", failedAt, tookAt)
	}

	if waited := tookAt.Sub(failedAt); waited < 900*time.Millisecond {
		t.Errorf("a connection was taken %s after an Accept failed, without its wait", waited)
	}

	if !echoed(held) {
		t.Error("what the forwarder carried was dropped when an Accept failed")
	}

	cancel()

	if err := waitEnded(t, ended); err != nil {
		t.Errorf("the forwarder ended with %v", err)
	}
}

// A DIAL THAT DOES NOT ANSWER WITHIN ITS BOUND, or one whose preamble cannot be written, closes
// the connection it was for, and not before the bound.
func TestADialPastItsBoundOrAPreambleUnwrittenClosesItsConnection(t *testing.T) {
	t.Parallel()

	short := roomy
	short.dial = 10 * tick

	hung := func(ctx context.Context) (net.Conn, error) {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	addr, _, _ := forwarding(t, loopback(t), hung, marked(t), short)
	start := time.Now()

	if c := dialFwd(t, addr); !closedByTheForwarder(t, c) {
		t.Error("a connection whose dial never answered was not closed")
	}

	if took := time.Since(start); took < short.dial || took > short.dial+5*time.Second {
		t.Errorf("a connection whose dial never answered was closed after %s, not its bound", took)
	}

	// A CONNECTION THAT CANNOT TAKE THE PREAMBLE.
	refusing := func(context.Context) (net.Conn, error) {
		ours, theirs := net.Pipe()
		_ = theirs.Close()

		return ours, nil
	}

	addr, _, _ = forwarding(t, loopback(t), refusing, marked(t), roomy)

	if c := dialFwd(t, addr); !closedByTheForwarder(t, c) {
		t.Error("a connection whose preamble could not be written was not closed")
	}

	// A HANDSHAKE THAT NEVER ENDS, a gateway that takes the connection and says nothing: the
	// preamble's write reads the handshake, which the dial's bound holds too.
	silentGW := loopback(t)

	go func() {
		for {
			c, err := silentGW.Accept()
			if err != nil {
				return
			}

			t.Cleanup(func() { _ = c.Close() })
		}
	}()

	handshaking := func(ctx context.Context) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, "tcp", silentGW.Addr().String())
		if err != nil {
			return nil, err
		}

		return tls.Client(c, &tls.Config{ServerName: "gateway.invalid", MinVersion: tls.VersionTLS13}), nil
	}

	addr, _, _ = forwarding(t, loopback(t), handshaking, marked(t), short)
	start = time.Now()

	if c := dialFwd(t, addr); !closedByTheForwarder(t, c) {
		t.Error("a connection whose gateway never finished its handshake was not closed")
	}

	if took := time.Since(start); took > short.dial+5*time.Second {
		t.Errorf("a connection whose gateway never finished its handshake was closed after %s", took)
	}

	// A DIAL THAT TAKES MOST OF THE BOUND, then a handshake that never ends: the two share one
	// bound, never one each.
	shared := roomy
	shared.dial = 2 * time.Second

	slow := func(ctx context.Context) (net.Conn, error) {
		time.Sleep(shared.dial * 9 / 10)

		return handshaking(ctx)
	}

	addr, _, _ = forwarding(t, loopback(t), slow, marked(t), shared)
	start = time.Now()

	if c := dialFwd(t, addr); !closedByTheForwarder(t, c) {
		t.Error("a connection whose slow dial met a stalled handshake was not closed")
	}

	if took := time.Since(start); took > shared.dial*3/2 {
		t.Errorf("a slow dial and a stalled handshake took %s together, past their one bound", took)
	}

	// A CONNECTION ANSWERED WITH AN ERROR is closed, never left.
	answeredc := make(chan net.Conn, 1)

	broken := func(context.Context) (net.Conn, error) {
		ours, theirs := net.Pipe()
		answeredc <- theirs

		return ours, errors.New("the dial failed after all")
	}

	addr, _, _ = forwarding(t, loopback(t), broken, marked(t), roomy)

	if c := dialFwd(t, addr); !closedByTheForwarder(t, c) {
		t.Error("a connection whose dialer answered an error was not closed")
	}

	answered := <-answeredc

	_ = answered.SetReadDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck // a read past it fails below

	if _, err := answered.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("the connection answered with an error: %v, want it closed", err)
	}

	// A NIL POINTER INSIDE THE INTERFACE, with an error or without one, is no connection, never a
	// panic.
	for _, withErr := range []bool{true, false} {
		typed := func(context.Context) (net.Conn, error) {
			var none *tls.Conn

			if withErr {
				return none, errors.New("the dial failed")
			}

			return none, nil
		}

		addr, _, _ = forwarding(t, loopback(t), typed, marked(t), roomy)

		if c := dialFwd(t, addr); !closedByTheForwarder(t, c) {
			t.Errorf("a dialer answering a nil pointer (with an error %v) left its connection open", withErr)
		}
	}

	// A DIALER THAT ANSWERS NEITHER is a connection lost, not a panic.
	neither := func(context.Context) (net.Conn, error) { return nil, nil }

	addr, _, _ = forwarding(t, loopback(t), neither, marked(t), roomy)

	if c := dialFwd(t, addr); !closedByTheForwarder(t, c) {
		t.Error("a connection whose dialer answered neither was not closed")
	}
}

// A LISTENER CLOSED UNDER THE FORWARDER ENDS IT, answering why, what it carried closed.
func TestAListenerClosedUnderTheForwarderEndsIt(t *testing.T) {
	t.Parallel()

	dial, _, _ := gateway(t, echo)
	l := loopback(t)
	addr, _, ended := forwarding(t, l, dial, marked(t), roomy)

	held := dialFwd(t, addr)
	if !echoed(held) {
		t.Fatal("a carried connection did not echo")
	}

	_ = l.Close()

	if err := waitEnded(t, ended); !errors.Is(err, net.ErrClosed) {
		t.Errorf("the forwarder ended with %v, want its listener closed", err)
	}

	if !closedByTheForwarder(t, held) {
		t.Error("a carried connection was left open when the forwarder's listener closed")
	}
}

// A FORWARDER WITH NO CREDENTIAL SERVES NOTHING: refused before anything is accepted, its
// listener closed.
func TestAForwarderWithNoCredentialServesNothing(t *testing.T) {
	t.Parallel()

	l := loopback(t)

	err := Serve(t.Context(), l, func(context.Context) (net.Conn, error) { return nil, errors.New("never dialled") },
		Credential{}, slog.New(slog.DiscardHandler))
	if !errors.Is(err, ErrCredential) {
		t.Errorf("Serve = %v, want ErrCredential", err)
	}

	if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("its listener: %v, want it closed", err)
	}
}

// recording is a connection that records, in order, the deadlines set on it and the writes it
// took.
type recording struct {
	net.Conn

	mu     sync.Mutex
	events []string
}

func (r *recording) note(e string) {
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
}

func deadlineEvent(kind string, d time.Time) string {
	if d.IsZero() {
		return kind + ":cleared"
	}

	return kind + ":set"
}

func (r *recording) SetDeadline(d time.Time) error {
	r.note(deadlineEvent("both", d))

	return r.Conn.SetDeadline(d)
}

func (r *recording) SetWriteDeadline(d time.Time) error {
	// A CLEAR TAKES A WHILE HERE, as the forwarder's goroutine may be slow to reach it: the echo
	// it carried is answered first, so a test that reads the events at the echo alone fails.
	if d.IsZero() {
		time.Sleep(20 * time.Millisecond)
	}

	r.note(deadlineEvent("write", d))

	return r.Conn.SetWriteDeadline(d)
}

func (r *recording) Write(b []byte) (int, error) {
	r.note("wrote")

	return r.Conn.Write(b)
}

// NO DEADLINE OUTLIVES WHAT IT BOUNDED: the preamble's is cleared once it is written, and each
// write's once it is taken, so a write a read makes is never held to either.
func TestNoDeadlineOutlivesWhatItBounded(t *testing.T) {
	t.Parallel()

	dial, _, _ := gateway(t, echo)
	held := make(chan *recording, 1)

	recorded := func(ctx context.Context) (net.Conn, error) {
		c, err := dial(ctx)
		if err != nil {
			return nil, err
		}

		r := &recording{Conn: c}
		held <- r

		return r, nil
	}

	addr, _, _ := forwarding(t, loopback(t), recorded, marked(t), roomy)

	if !echoed(dialFwd(t, addr)) {
		t.Fatal("a carried connection did not echo")
	}

	r := <-held

	// THE CLEAR FOLLOWS THE WRITE ON THE FORWARDER'S OWN GOROUTINE, which the echo's arrival here
	// is not ordered with: the gateway can answer, and this test read its answer, before the
	// forwarder has cleared the deadline its write set. So the events are read once the browser's
	// write was taken and what followed it settled, within a bound, never at the echo alone.
	lastWrite := func(events []string) string {
		var last string

		for _, e := range events[min(3, len(events)):] {
			if strings.HasPrefix(e, "write:") {
				last = e
			}
		}

		return last
	}

	var events []string

	for deadline := time.Now().Add(5 * time.Second); ; {
		r.mu.Lock()
		events = slices.Clone(r.events)
		r.mu.Unlock()

		if lastWrite(events) == "write:cleared" || time.Now().After(deadline) {
			break
		}

		time.Sleep(time.Millisecond)
	}

	if len(events) < 3 || !slices.Equal(events[:3], []string{"both:set", "wrote", "both:cleared"}) {
		t.Fatalf("the preamble's deadlines: %v, want it set, written and cleared", events)
	}

	if got := lastWrite(events); got != "write:cleared" {
		t.Errorf("after the browser's write the gateway's write deadline was %q, want it cleared; %v", got, events)
	}

	// THE BROWSER'S WRITE WAS ITSELF BETWEEN A SET AND ITS CLEAR, never written without its bound.
	if !slices.Contains(events[3:], "wrote") || !slices.Equal(events[len(events)-3:], []string{"write:set", "wrote", "write:cleared"}) {
		t.Errorf("the browser's write: %v, want it set, written and cleared", events)
	}
}

// A GATEWAY THAT REFUSES OR ENDS THE HANDSHAKE IS SAID AS SUCH, from what crypto/tls really
// answers through the pinned dialer: an alert it sent, a peer that speaks no TLS, one that hangs
// up before it answers, and one holding another key.
func TestAFailedHandshakeIsSaidByWhatTheGatewayDid(t *testing.T) {
	t.Parallel()

	serve := func(t *testing.T, answer func(context.Context, net.Conn)) netip.AddrPort {
		t.Helper()

		ctx := t.Context()

		l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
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
					defer func() { _ = c.Close() }()

					answer(ctx, c)
				}()
			}
		}()

		return netip.MustParseAddrPort(l.Addr().String())
	}

	gw := httptest.NewUnstartedServer(nil)
	gw.StartTLS()
	t.Cleanup(gw.Close)

	cert := gw.TLS.Certificates
	pinned := sha256.Sum256(gw.Certificate().RawSubjectPublicKeyInfo)

	for name, tc := range map[string]struct {
		answer   func(context.Context, net.Conn)
		identity [32]byte
		want     string
	}{
		// TLS 1.2 AT MOST, which the dialer's 1.3 refuses: the gateway sends protocol_version.
		"alert": {answer: func(ctx context.Context, c net.Conn) {
			_ = tls.Server(c, &tls.Config{Certificates: cert, MaxVersion: tls.VersionTLS12}).HandshakeContext(ctx) //nolint:errcheck // its failure is the case
		}, identity: pinned, want: "tls"},
		"not TLS": {answer: func(_ context.Context, c net.Conn) {
			_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n")) //nolint:errcheck // the case
		}, identity: pinned, want: "tls"},
		// THE HELLO READ WHOLE, then a close: one with the hello unread is a reset, as the kernel
		// answers a close over unread bytes.
		"hung up": {answer: func(_ context.Context, c net.Conn) {
			var header [5]byte
			if _, err := io.ReadFull(c, header[:]); err != nil {
				return
			}

			_, _ = io.CopyN(io.Discard, c, int64(header[3])<<8|int64(header[4])) //nolint:errcheck // then the close
		}, identity: pinned, want: "eof"},
		"another key": {answer: func(ctx context.Context, c net.Conn) {
			_ = tls.Server(c, &tls.Config{Certificates: cert}).HandshakeContext(ctx) //nolint:errcheck // the client refuses it
		}, want: "identity"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			addr := serve(t, tc.answer)

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			c, err := PinnedDialer(Grant{Credential: marked(t), Gateway: addr, Identity: tc.identity})(ctx)
			if err == nil {
				_ = c.Close()

				t.Fatal("the handshake was taken")
			}

			if got := dialClass(err); got != tc.want {
				t.Errorf("dialClass(%v) = %q, want %q", err, got, tc.want)
			}
		})
	}
}

// A FAILED DIAL IS SAID IN A CLOSED WORD THAT TELLS ITS HOPS APART, never its text, which may
// name the gateway's address: the one line a MicroVM's log gives the node to read.
func TestAFailedDialIsSaidInAWordThatTellsWhereItFailed(t *testing.T) {
	t.Parallel()

	dial := func(err error) error { return &net.OpError{Op: "dial", Net: "tcp", Err: err} }

	for err, want := range map[error]string{
		fmt.Errorf("handshake: %w", ErrGatewayIdentity):   "identity",
		dial(context.DeadlineExceeded):                    "timeout",
		dial(os.ErrDeadlineExceeded):                      "timeout",
		dial(syscall.ECONNREFUSED):                        "refused",
		dial(syscall.ENETUNREACH):                         "unreachable",
		dial(syscall.EHOSTUNREACH):                        "unreachable",
		dial(syscall.EPERM):                               "denied",
		dial(syscall.EACCES):                              "denied",
		&net.OpError{Op: "read", Err: syscall.ECONNRESET}: "reset",
		&net.OpError{Op: "write", Err: syscall.EPIPE}:     "reset",
		dial(syscall.EADDRNOTAVAIL):                       "dial",
		errors.New("anything else"):                       "other",
	} {
		if got := dialClass(err); got != want {
			t.Errorf("dialClass(%v) = %q, want %q", err, got, want)
		}
	}
}
