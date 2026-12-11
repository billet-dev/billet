//go:build linux

package guestbrowser

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"testing"
	"time"
)

// relayFixture is a relay serving on a loopback listener of its own, joined to a forwarder at a
// Unix socket that echoes what it is sent, upper-cased never: back exactly; it answers the
// relay's address, the forwarder's listener, a cancel and the relay's answer when it ends.
func relayFixture(t *testing.T, limit int) (string, net.Listener, context.CancelFunc, <-chan error) {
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

				_, _ = io.Copy(c, c) //nolint:errcheck // the echo ends with its client
			}()
		}
	}()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	ended := make(chan error, 1)

	go func() { ended <- serveRelay(ctx, l, socket, limit, slog.New(slog.DiscardHandler)) }()

	return l.Addr().String(), fwd, cancel, ended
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

// THE RELAY JOINS CHROME'S CONNECTION TO THE FORWARDER, BYTE FOR BYTE: what is sent comes back
// through the forwarder exactly, a half close is carried so the far side's answer still arrives,
// and the relay's end closes every connection it joined.
func TestTheRelayJoinsAConnectionToTheForwarderByteForByte(t *testing.T) {
	t.Parallel()

	addr, _, cancel, ended := relayFixture(t, 4)
	c := dialRelay(t, addr)

	sent := []byte("CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n\x00\xff")
	if _, err := c.Write(sent); err != nil {
		t.Fatal(err)
	}

	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}

	got, err := io.ReadAll(c)
	if err != nil || !bytes.Equal(got, sent) {
		t.Errorf("through the relay: %q, %v; want %q", got, err, sent)
	}

	// ITS END CLOSES WHAT IT JOINED.
	held := dialRelay(t, addr)
	if _, err := held.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}

	one := make([]byte, 1)
	if _, err := io.ReadFull(held, one); err != nil {
		t.Fatal(err)
	}

	cancel()

	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("the relay ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the relay did not end")
	}

	_ = held.SetReadDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck // a read past it fails the test either way

	if _, err := held.Read(one); !errors.Is(err, io.EOF) && !isReset(err) {
		t.Errorf("a joined connection after the relay ended: %v, want it closed", err)
	}
}

func isReset(err error) bool {
	var op *net.OpError

	return errors.As(err, &op) && !op.Timeout()
}

// A CONNECTION THE FORWARDER DOES NOT TAKE IS CLOSED, and one past the relay's limit is closed at
// once, the relay carrying on.
func TestTheRelayClosesWhatItCannotCarry(t *testing.T) {
	t.Parallel()

	addr, fwd, _, _ := relayFixture(t, 1)

	held := dialRelay(t, addr)
	if _, err := held.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}

	one := make([]byte, 1)
	if _, err := io.ReadFull(held, one); err != nil {
		t.Fatal(err)
	}

	// PAST THE LIMIT, closed at once.
	past := dialRelay(t, addr)
	_ = past.SetReadDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck // a read past it fails the test either way

	if _, err := past.Read(one); !errors.Is(err, io.EOF) && !isReset(err) {
		t.Errorf("a connection past the limit: %v, want it closed", err)
	}

	_ = held.Close()

	// THE FORWARDER GONE: a connection it cannot take is closed.
	_ = fwd.Close()

	time.Sleep(100 * time.Millisecond)

	orphan := dialRelay(t, addr)
	_ = orphan.SetReadDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck // a read past it fails the test either way

	if _, err := orphan.Read(one); !errors.Is(err, io.EOF) && !isReset(err) {
		t.Errorf("a connection the forwarder cannot take: %v, want it closed", err)
	}
}

// A MICROVM'S ENGINE SERVES NO RELAY IT COULD NOT: a port that is not a fixed one, the DevTools
// port, or no forwarder's socket is refused before anything is listened on.
func TestAMicroVMEngineServesNoRelayItCouldNot(t *testing.T) {
	t.Parallel()

	for why, c := range map[string]Config{
		"no port":               {DevToolsPort: 9222, EgressSocket: "/run/x.sock"},
		"a port below 1024":     {DevToolsPort: 9222, EgressPort: 80, EgressSocket: "/run/x.sock"},
		"an ephemeral port":     {DevToolsPort: 9222, EgressPort: ephemeralPorts, EgressSocket: "/run/x.sock"},
		"the DevTools port":     {DevToolsPort: 9222, EgressPort: 9222, EgressSocket: "/run/x.sock"},
		"no forwarder's socket": {DevToolsPort: 9222, EgressPort: 9223},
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
		l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		ls[i] = l
		t.Cleanup(func() { _ = l.Close() })
	}

	e := NewEngine(Config{User: "nobody", State: t.TempDir(), Launches: t.TempDir(), DevToolsPort: 9222, EgressPort: 9222,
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
