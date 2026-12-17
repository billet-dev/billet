//go:build linux

package guestbrowser

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

// forwarder is a stand-in for the agent's forwarder at a Unix socket of its own: streaming, it
// echoes what it reads as it reads it; otherwise it answers what it read only once its client
// has hung up its side, so only a half close it was carried gets an answer.
func forwarder(t *testing.T, streaming bool) (string, net.Listener) {
	t.Helper()

	socket := filepath.Join(t.TempDir(), "forwarder.sock")

	fwd, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = fwd.Close() })

	go func() {
		for {
			c, err := fwd.Accept()
			if err != nil {
				return
			}

			go func() {
				defer func() { _ = c.Close() }()

				if streaming {
					_, _ = io.Copy(c, c) //nolint:errcheck // the echo ends with its client

					return
				}

				if got, err := io.ReadAll(c); err == nil {
					_, _ = c.Write(got) //nolint:errcheck // the test reads what arrived
				}
			}()
		}
	}()

	return socket, fwd
}

// relayOn serves a relay on a loopback listener of its own, joined to socket; it answers the
// relay's address, a cancel and the relay's answer when it ends.
func relayOn(t *testing.T, l net.Listener, socket string, limit int) (string, context.CancelFunc, <-chan error) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	ended := make(chan error, 1)

	go func() { ended <- serveRelay(ctx, l, socket, limit, slog.New(slog.DiscardHandler)) }()

	return l.Addr().String(), cancel, ended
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

func dialRelay(t *testing.T, addr string) *net.TCPConn {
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

// echoed is whether one byte sent on c comes back within a bound.
func echoed(c net.Conn) bool {
	if _, err := c.Write([]byte("x")); err != nil {
		return false
	}

	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck // a read past it answers false

	one := make([]byte, 1)
	_, err := io.ReadFull(c, one)

	return err == nil && one[0] == 'x'
}

// closedByTheRelay is whether c's next read says its far end closed it: an end, or a reset of
// what it was sent and never read.
func closedByTheRelay(t *testing.T, c net.Conn) bool {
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
		t.Fatal("the relay did not end")

		return nil
	}
}

// THE RELAY JOINS CHROME'S CONNECTION TO THE FORWARDER, BYTE FOR BYTE: what is sent arrives
// exactly, a half close is carried so the far side's answer, written only after it, still
// arrives, and the relay's end closes every connection it joined.
func TestTheRelayJoinsAConnectionToTheForwarderByteForByte(t *testing.T) {
	t.Parallel()

	socket, _ := forwarder(t, false)
	addr, _, _ := relayOn(t, loopback(t), socket, 4)
	c := dialRelay(t, addr)

	sent := []byte("CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n\x00\xff")
	if _, err := c.Write(sent); err != nil {
		t.Fatal(err)
	}

	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}

	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck // a read past it fails below

	if got, err := io.ReadAll(c); err != nil || !bytes.Equal(got, sent) {
		t.Errorf("through the relay: %q, %v; want %q", got, err, sent)
	}

	// ITS END CLOSES WHAT IT JOINED.
	streamSocket, _ := forwarder(t, true)
	addr, cancel, ended := relayOn(t, loopback(t), streamSocket, 4)

	held := dialRelay(t, addr)
	if !echoed(held) {
		t.Fatal("a joined connection did not echo")
	}

	cancel()

	if err := waitEnded(t, ended); err != nil {
		t.Errorf("the relay ended with %v", err)
	}

	if !closedByTheRelay(t, held) {
		t.Error("a joined connection was left open when the relay ended")
	}
}

// ONE PAST THE RELAY'S LIMIT IS CLOSED AT ONCE, and the relay carries on: once a connection it
// carried ends, a new one is joined again.
func TestTheRelayClosesWhatIsPastItsLimitAndCarriesOn(t *testing.T) {
	t.Parallel()

	socket, _ := forwarder(t, true)
	addr, _, _ := relayOn(t, loopback(t), socket, 1)

	held := dialRelay(t, addr)
	if !echoed(held) {
		t.Fatal("the first connection did not echo")
	}

	if past := dialRelay(t, addr); !closedByTheRelay(t, past) {
		t.Error("a connection past the limit was not closed")
	}

	_ = held.Close()

	// ITS SLOT IS GIVEN BACK once the join's two directions end, a moment after the close.
	for deadline := time.Now().Add(10 * time.Second); ; {
		if echoed(dialRelay(t, addr)) {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("the relay carried nothing once its one connection ended")
		}

		time.Sleep(20 * time.Millisecond)
	}
}

// A CONNECTION THE FORWARDER DOES NOT TAKE IS CLOSED, the relay well within its limit.
func TestTheRelayClosesWhatTheForwarderDoesNotTake(t *testing.T) {
	t.Parallel()

	socket, fwd := forwarder(t, true)
	_ = fwd.Close()

	addr, _, _ := relayOn(t, loopback(t), socket, 4)

	if orphan := dialRelay(t, addr); !closedByTheRelay(t, orphan) {
		t.Error("a connection the forwarder cannot take was not closed")
	}
}

// failingListener is a listener whose next Accept fails once, as one out of descriptors does,
// when it is told to.
type failingListener struct {
	net.Listener
	fail chan struct{}
	// waiting is told each time an Accept has committed to waiting for a connection, past its
	// check of fail, so a test knows which Accept a connection meets.
	waiting chan struct{}
}

var errOutOfDescriptors = &net.OpError{Op: "accept", Net: "tcp", Err: syscall.EMFILE}

func (f *failingListener) Accept() (net.Conn, error) {
	select {
	case <-f.fail:
		f.fail = nil

		return nil, errOutOfDescriptors
	default:
		if f.waiting != nil {
			select {
			case f.waiting <- struct{}{}:
			default:
			}
		}

		return f.Listener.Accept()
	}
}

// AN ACCEPT THAT FAILS IS TRIED AGAIN A SECOND LATER, as running out of descriptors passes: what
// the relay had joined is left joined, a connection waiting meanwhile is joined once it tries
// again, never at once, and the relay ends cleanly with its context.
func TestAnAcceptThatFailsIsTriedAgain(t *testing.T) {
	t.Parallel()

	socket, _ := forwarder(t, true)
	fail := make(chan struct{})

	l := &failingListener{Listener: loopback(t), fail: fail, waiting: make(chan struct{}, 8)}
	addr, cancel, ended := relayOn(t, l, socket, 4)

	held := dialRelay(t, addr)
	if !echoed(held) {
		t.Fatal("a joined connection did not echo")
	}

	// THE ACCEPT ALREADY WAITING takes the next connection; the one after it fails. It is waited
	// for, the first Accept's word and then the second's, so the connection it takes is certain.
	for range 2 {
		select {
		case <-l.waiting:
		case <-time.After(10 * time.Second):
			t.Fatal("the relay did not wait for a connection again")
		}
	}

	close(fail)

	if !echoed(dialRelay(t, addr)) {
		t.Fatal("the connection the waiting Accept took did not echo")
	}

	start := time.Now()

	if !echoed(dialRelay(t, addr)) {
		t.Fatal("the relay carried nothing after an Accept that failed")
	}

	if took := time.Since(start); took < 500*time.Millisecond {
		t.Errorf("a connection was joined %s after an Accept failed, without its wait", took)
	}

	if !echoed(held) {
		t.Error("what the relay had joined was dropped when an Accept failed")
	}

	cancel()

	if err := waitEnded(t, ended); err != nil {
		t.Errorf("the relay ended with %v", err)
	}
}

// A LISTENER CLOSED UNDER THE RELAY ENDS IT AT ONCE, answering why, every connection it joined
// closed: a relay that cannot accept serves nothing.
func TestAListenerClosedUnderTheRelayEndsItAndWhatItJoined(t *testing.T) {
	t.Parallel()

	socket, _ := forwarder(t, true)
	l := loopback(t)
	addr, _, ended := relayOn(t, l, socket, 4)

	held := dialRelay(t, addr)
	if !echoed(held) {
		t.Fatal("a joined connection did not echo")
	}

	_ = l.Close()

	if err := waitEnded(t, ended); !errors.Is(err, net.ErrClosed) {
		t.Errorf("the relay ended with %v, want its listener closed", err)
	}

	if !closedByTheRelay(t, held) {
		t.Error("a joined connection was left open when the relay's listener closed")
	}
}

// A MICROVM'S CHROME IS STARTED WITH THE RELAY AS ITS PROXY, and a Firecracker guest's with none.
func TestOnlyAMicroVMsChromeIsStartedWithTheRelayAsItsProxy(t *testing.T) {
	t.Parallel()

	b := &browser{id: Identity{}, profile: "/p"}
	relay := "--proxy-server=http://127.0.0.1:9223"

	micro := NewEngine(Config{MicroVM: true, Launches: "/l", DevToolsPort: 9222, EgressPort: 9223}).launchArgs(b, Addition{Args: []string{"--x"}})
	if !slices.Contains(micro, relay) || micro[len(micro)-1] != "about:blank" || micro[len(micro)-2] != "--x" {
		t.Errorf("a MicroVM's Chrome is started with %q", micro)
	}

	for _, arg := range NewEngine(Config{EgressPort: 9223}).launchArgs(b, Addition{}) {
		if len(arg) >= len("--proxy-server") && arg[:len("--proxy-server")] == "--proxy-server" {
			t.Errorf("a Firecracker guest's Chrome is started with %q", arg)
		}
	}
}

// A MICROVM'S ENGINE SERVES NO RELAY IT COULD NOT: a port that is not a fixed one, the DevTools
// port, or a forwarder's socket by no absolute, clean path is refused before anything is
// listened on.
func TestAMicroVMEngineServesNoRelayItCouldNot(t *testing.T) {
	t.Parallel()

	for why, c := range map[string]Config{
		"no port":               {DevToolsPort: 9222, EgressSocket: "/run/x.sock"},
		"a port below 1024":     {DevToolsPort: 9222, EgressPort: 80, EgressSocket: "/run/x.sock"},
		"an ephemeral port":     {DevToolsPort: 9222, EgressPort: ephemeralPorts, EgressSocket: "/run/x.sock"},
		"the DevTools port":     {DevToolsPort: 9222, EgressPort: 9222, EgressSocket: "/run/x.sock"},
		"no forwarder's socket": {DevToolsPort: 9222, EgressPort: 9223},
		"a relative socket":     {DevToolsPort: 9222, EgressPort: 9223, EgressSocket: "run/x.sock"},
		"an unclean socket":     {DevToolsPort: 9222, EgressPort: 9223, EgressSocket: "/run/../x.sock"},
	} {
		if err := NewEngine(c).relayConfig(); !errors.Is(err, errRelayConfig) {
			t.Errorf("%s: %v, want errRelayConfig", why, err)
		}
	}

	if err := NewEngine(Config{DevToolsPort: 9222, EgressPort: 9223, EgressSocket: "/run/x.sock"}).relayConfig(); err != nil {
		t.Errorf("a relay it can serve: %v", err)
	}
}

// A MICROVM'S ENGINE WITH A RELAY IT COULD NOT SERVE SERVES NOTHING: refused before its
// namespace is asked, every listener it was handed closed, nothing recorded.
func TestAMicroVMEngineWithARelayItCouldNotServeServesNothing(t *testing.T) {
	t.Parallel()

	var ls [4]net.Listener

	for i := range ls {
		ls[i] = loopback(t)
	}

	e := NewEngine(Config{User: "nobody", State: t.TempDir(), MicroVM: true, Launches: t.TempDir(), DevToolsPort: 9222, EgressPort: 9222,
		EgressSocket: "/run/x.sock"})

	err := ServeOn(t.Context(), e, Listeners{Control: ls[0], CDP: ls[1], View: ls[2], Input: ls[3]})
	if !errors.Is(err, errRelayConfig) {
		t.Fatalf("ServeOn = %v, want errRelayConfig", err)
	}

	if e.namespaced {
		t.Error("an engine refused its relay was proved in its namespace")
	}

	for i, l := range ls {
		if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
			t.Errorf("listener %d: %v, want it closed", i, err)
		}
	}
}

// A RESET ENDS THE JOIN, never carried as a clean end: a forwarder that says nothing back would
// hold the relay's slot for as long as it stayed silent.
func TestAResetEndsTheJoinWhateverTheForwarderSays(t *testing.T) {
	t.Parallel()

	socket := filepath.Join(t.TempDir(), "forwarder.sock")

	fwd, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = fwd.Close() })

	joined := make(chan struct{})

	go func() {
		for first := true; ; first = false {
			c, err := fwd.Accept()
			if err != nil {
				return
			}

			go func(silent bool) {
				defer func() { _ = c.Close() }()

				if !silent {
					_, _ = io.Copy(c, c) //nolint:errcheck // the echo ends with its client

					return
				}

				// SILENT: it takes what it is sent and says nothing until the test ends.
				close(joined)
				_, _ = io.Copy(io.Discard, c) //nolint:errcheck // it reads to whatever end it is given
				<-t.Context().Done()
			}(first)
		}
	}()

	addr, _, _ := relayOn(t, loopback(t), socket, 1)

	reset := dialRelay(t, addr)

	select {
	case <-joined:
	case <-time.After(10 * time.Second):
		t.Fatal("the relay never joined the first connection")
	}

	if err := reset.SetLinger(0); err != nil {
		t.Fatal(err)
	}

	_ = reset.Close()

	for deadline := time.Now().Add(10 * time.Second); ; {
		if echoed(dialRelay(t, addr)) {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("a reset connection's slot was held by its silent forwarder")
		}

		time.Sleep(20 * time.Millisecond)
	}
}

// THE RELAY SAYS A FAILED DIAL OF THE FORWARDER IN A CLOSED WORD, never its text, which names the
// socket's path: one for each way the agent's forwarder can fail to take it.
func TestTheRelaySaysAFailedDialInAClosedWord(t *testing.T) {
	t.Parallel()

	dial := func(err error) error {
		return &net.OpError{Op: "dial", Net: "unix", Err: &os.SyscallError{Syscall: "connect", Err: err}}
	}

	for err, want := range map[error]string{
		dial(syscall.ENOENT):         "absent",
		dial(syscall.ECONNREFUSED):   "refused",
		dial(syscall.EAGAIN):         "busy",
		dial(syscall.EACCES):         "denied",
		dial(syscall.EPERM):          "denied",
		dial(os.ErrDeadlineExceeded): "timeout",
		context.DeadlineExceeded:     "timeout",
		dial(syscall.EADDRNOTAVAIL):  "other",
		errors.New("anything else"):  "other",
	} {
		if got := dialClass(err); got != want {
			t.Errorf("dialClass(%v) = %q, want %q", err, got, want)
		}
	}
}
