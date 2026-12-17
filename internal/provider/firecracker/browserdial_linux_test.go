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
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/provider"
)

// dialHarness is a browser session launched under a harness whose VMM's vsock socket is a
// stand-in listening as this test's uid, which its record says the microVM's is.
func dialHarness(t *testing.T) (*harness, net.Listener) {
	t.Helper()

	if os.Getuid() == 0 {
		t.Skip("the handshake refuses a VMM answering as root, and the stand-in answers as this test's uid")
	}

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := launchBrowser(t, h, aBrowserSpec(), want); err != nil {
		t.Fatalf("LaunchBrowser: %v", err)
	}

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

	return h, first
}

// A SESSION'S DIAL JUDGES ITS RECORD UNDER THE LEASE'S LOCK (#1126): a dial waiting on the lock
// judges the record as it is once it holds it, so one refused meanwhile is refused, and its VMM's
// socket is never connected.
func TestABrowsersDialJudgesItsRecordUnderTheLock(t *testing.T) {
	t.Parallel()

	h, _ := dialHarness(t)

	var connected atomic.Bool

	h.p.vsockConnect = func(ctx context.Context, path string) (net.Conn, error) {
		connected.Store(true)

		var d net.Dialer

		return d.DialContext(ctx, "unix", path)
	}

	waiting := make(chan struct{}, 1)

	h.p.lifecycleWaits = func(string, int) {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}

	unlock, err := h.p.lockLease(t.Context(), theInstance)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)

	go func() {
		_, err := h.p.DialBrowser(t.Context(), theInstance, theSession, guestbrowser.CDPPort)
		done <- err
	}()

	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		unlock()
		t.Fatal("the dial never waited on the lease's lock")
	}

	// UNDER THE LOCK THE DIAL WAITS ON, THE RECORD IS MADE ONE NOT RELEASED.
	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		unlock()
		t.Fatal(err)
	}

	res.Released = false
	if err := h.p.writeResources(j, res); err != nil {
		unlock()
		t.Fatal(err)
	}

	unlock()

	if err := <-done; !errors.Is(err, provider.ErrWorkspaceNotRunning) {
		t.Errorf("a dial whose record was refused while it waited answered %v, want it refused", err)
	}

	if connected.Load() {
		t.Error("a dial whose record was refused connected its VMM's socket")
	}
}

// A SESSION'S DIAL CONNECTS ITS VMM UNDER THE LEASE'S LOCK AND HANDSHAKES WITHOUT IT (#1126): at the
// connect, a teardown asking for the lock does not get it, and one that did would replace the socket
// under it, which a connect outside the lock would then reach; and while the guest's handshake is
// stalled, the lock is free. The stream the dial answers is the first VMM's.
func TestABrowsersDialConnectsUnderTheLockAndHandshakesWithoutIt(t *testing.T) {
	t.Parallel()

	h, first := dialHarness(t)

	// AT THE CONNECT, A TEARDOWN ASKS FOR THE LOCK. Only one the dial let go of is got, and that one
	// replaces the VMM's socket under it before the dial connects, as a teardown and a relaunch would.
	var second net.Listener

	h.p.vsockConnect = func(ctx context.Context, path string) (net.Conn, error) {
		asked, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()

		unlock, err := h.p.lockLease(asked, theInstance)

		switch {
		case err == nil:
			if rerr := os.Remove(path); rerr == nil {
				if l, lerr := (&net.ListenConfig{}).Listen(t.Context(), "unix", path); lerr == nil {
					second = l
				}
			}

			unlock()
		case !errors.Is(err, context.DeadlineExceeded):
			return nil, err
		}

		var d net.Dialer

		return d.DialContext(ctx, "unix", path)
	}

	t.Cleanup(func() {
		if second != nil {
			_ = second.Close()
		}
	})

	// THE FIRST VMM READS THE HANDSHAKE, THEN STALLS until told to answer.
	stalled, answer, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
	served := make(chan error, 1)

	t.Cleanup(func() { <-exited })

	go func() {
		defer close(exited)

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

		select {
		case <-answer:
		case <-t.Context().Done():
			return
		}

		if _, err := io.WriteString(conn, "OK 1234\nfirst\n"); err != nil {
			served <- err

			return
		}

		served <- nil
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
	case <-stalled:
	case got := <-done:
		t.Fatalf("the dial ended before its handshake was stalled: %v", got.err)
	case <-time.After(10 * time.Second):
		t.Fatal("the dial never made its handshake")
	}

	// WHILE THE HANDSHAKE IS STALLED, THE LOCK IS FREE, within a bound short of the handshake's own.
	taken, cancel := context.WithTimeout(t.Context(), vsockHandshakeTimeout/2)
	defer cancel()

	unlock, err := h.p.lockLease(taken, theInstance)
	if err != nil {
		close(answer)
		t.Fatalf("the lease's lock was held through the guest's handshake: %v", err)
	}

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

	// THE STREAM IS THE FIRST VMM'S, read within a bound.
	conn, ok := got.stream.(net.Conn)
	if !ok {
		t.Fatalf("the dial's stream is a %T", got.stream)
	}

	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if line, err := bufio.NewReader(got.stream).ReadString('\n'); err != nil || line != "first\n" {
		t.Errorf("the stream answered %q, %v, want the first VMM's", line, err)
	}

	if second != nil {
		t.Error("a teardown got the lease's lock at the dial's connect, and replaced the VMM's socket under it")
	}
}
