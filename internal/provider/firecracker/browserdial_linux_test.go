//go:build linux

package firecracker

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/guestbrowser"
)

// A SESSION'S DIAL CONNECTS ITS VMM UNDER THE LEASE'S LOCK AND HANDSHAKES WITHOUT IT (#1126): the
// record is judged and the VMM's own vsock socket connected with the lock held, so a VMM that
// replaced it under the same name, which may be given the same jail uid, is never reached; and the
// guest's handshake is made with the lock let go, so a slow guest holds up no teardown. Here the lock
// is asked for at the connect and must be held; the handshake is stalled, and the lock taken
// meanwhile and the socket's path unlinked and bound again under it, as a replacement would; and the
// stream the dial answers is still the first VMM's, the second never reached.
func TestABrowsersDialConnectsUnderTheLockAndHandshakesWithoutIt(t *testing.T) {
	t.Parallel()

	if os.Getuid() == 0 {
		t.Skip("the handshake refuses a VMM answering as root, and the stand-in answers as this test's uid")
	}

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := launchBrowser(t, h, aBrowserSpec(), want); err != nil {
		t.Fatalf("LaunchBrowser: %v", err)
	}

	// THE STAND-IN VMM ANSWERS AS THIS TEST'S UID, which the record says the microVM's is.
	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.UID = os.Getuid()
	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	path := j.vsockPath()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	first, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	if err != nil {
		t.Fatalf("listen as the first VMM at %s: %v", path, err)
	}
	t.Cleanup(func() { _ = first.Close() })

	// AT THE CONNECT, THE LOCK IS HELD: another asking for it waits past a bound.
	heldAtConnect := make(chan bool, 1)

	h.p.vsockConnect = func(ctx context.Context, path string) (net.Conn, error) {
		asked, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()

		unlock, err := h.p.lockLease(asked, theInstance)
		if err == nil {
			unlock()
		}

		heldAtConnect <- err != nil

		var d net.Dialer

		return d.DialContext(ctx, "unix", path)
	}

	// THE FIRST VMM READS THE HANDSHAKE, THEN STALLS until told to answer.
	stalled, answer := make(chan struct{}), make(chan struct{})
	served := make(chan error, 1)

	go func() {
		conn, err := first.Accept()
		if err != nil {
			served <- err

			return
		}
		defer conn.Close()

		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil || !strings.HasPrefix(line, "CONNECT ") {
			served <- errors.Join(err, errors.New("the dial asked no CONNECT"))

			return
		}

		close(stalled)
		<-answer

		if _, err := io.WriteString(conn, "OK 1234\nfirst\n"); err != nil {
			served <- err

			return
		}

		served <- nil

		// HELD OPEN until the test has read what it said, and the dial's stream closed.
		if _, err := io.Copy(io.Discard, conn); err != nil {
			return
		}
	}()

	type dialed struct {
		stream io.ReadWriteCloser
		err    error
	}

	done := make(chan dialed, 1)

	go func() {
		stream, err := h.p.DialBrowser(t.Context(), theInstance, theSession, guestbrowser.CDPPort)
		done <- dialed{stream, err}
	}()

	select {
	case held := <-heldAtConnect:
		if !held {
			t.Error("the dial connected the VMM's socket with the lease's lock let go")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the dial never connected")
	}

	select {
	case <-stalled:
	case err := <-served:
		t.Fatalf("the first VMM was not asked its handshake: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the dial never made its handshake")
	}

	// WHILE THE HANDSHAKE IS STALLED, THE LOCK IS FREE: a teardown takes it, and replaces the socket.
	taken, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	unlock, err := h.p.lockLease(taken, theInstance)
	if err != nil {
		t.Fatalf("the lease's lock was held through the guest's handshake: %v", err)
	}

	if err := os.Remove(path); err != nil {
		unlock()
		t.Fatal(err)
	}

	second, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	if err != nil {
		unlock()
		t.Fatalf("listen as the second VMM: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })

	unlock()
	close(answer)

	got := <-done
	if got.err != nil {
		t.Fatalf("DialBrowser: %v", got.err)
	}
	defer got.stream.Close()

	if err := <-served; err != nil {
		t.Fatalf("the first VMM: %v", err)
	}

	// THE STREAM IS THE FIRST VMM'S.
	line, err := bufio.NewReader(got.stream).ReadString('\n')
	if err != nil || line != "first\n" {
		t.Errorf("the stream answered %q, %v, want the first VMM's", line, err)
	}

	// AND THE SECOND WAS NEVER REACHED.
	listener, ok := second.(*net.UnixListener)
	if !ok {
		t.Fatalf("the second VMM's listener is a %T", second)
	}

	if err := listener.SetDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}

	if conn, err := second.Accept(); err == nil {
		_ = conn.Close()
		t.Error("the VMM that replaced the first under its name was reached")
	}
}
