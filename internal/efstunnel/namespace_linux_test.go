//go:build linux

package efstunnel

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/workspacenet"
)

// A TUNNEL'S LISTENER TAKES ONLY ITS OWN WORKSPACE'S GUEST (#1178). Laid out as a node lays out
// two workspaces: each workspace's namespace holds a device carrying the same gateway, as every
// fork of a golden is given the same address; the device's peer is in a namespace standing for
// the guest; the listener is made in the first workspace's namespace on its device and gateway
// (workspacenet's ListenHome) and carried by a tunnel whose upstream is a mount target in the
// test's own namespace, as the node's is in its own. Measured:
//
//   - the first's guest, from a reserved port, is carried to its mount target;
//   - the first's guest, from an unreserved port, is refused by the tunnel;
//   - the second's guest, dialling the same gateway, is refused, its namespace holding no
//     listener, and once the second has a tunnel of its own it reaches only that one's mount
//     target;
//   - a namespace with a route into the first's, through another of its devices, is refused:
//     the listener is bound to its guest's device, so a connection to the gateway arriving
//     on any other is not its; a listener in the same namespace bound to no device is
//     reached by the same route, so the refusal is the binding's and not the route's;
//   - the first's guest, routed to another of its namespace's addresses, is refused: the
//     listener is bound to the gateway, not to every address the namespace holds.
//
// The namespace's own nft rules are not laid, so what is measured is the listener and the
// tunnel alone. Needs root, to make namespaces, and CI runs its tests as an account that
// is not, so it skips there: its record is credential-homes.md's. It makes nothing in the
// test's own namespace.
func TestATunnelsListenerTakesOnlyItsOwnWorkspacesGuest(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("making network namespaces needs root")
	}

	gateway := netip.MustParseAddr("172.31.255.1")
	guestAddr := "172.31.255.2/30"
	home := netip.AddrPortFrom(gateway, workspacenet.HomePort)

	first, firstGuest := namespace(t), namespace(t)
	second, secondGuest := namespace(t), namespace(t)
	elsewhere := namespace(t)

	link(t, first, "wa", gateway.String()+"/30", firstGuest, "ga", guestAddr)
	link(t, second, "wb", gateway.String()+"/30", secondGuest, "gb", guestAddr)
	link(t, first, "wx", "10.99.0.1/30", elsewhere, "ex", "10.99.0.2/30")
	ipIn(t, elsewhere, "route", "add", gateway.String()+"/32", "via", "10.99.0.1")

	ln, err := first.ListenHome(t.Context(), "wa", gateway)
	if err != nil {
		t.Fatalf("ListenHome in the first workspace's namespace: %v", err)
	}

	// CLOSED SHOULD THE TEST END BEFORE THE TUNNEL CARRIES IT; a second close is nothing.
	t.Cleanup(func() { _ = ln.Close() })

	mFirst := newMountTarget(t, identity().ServerName())
	tFirst := testTunnel(t, mFirst, true)

	if err := tFirst.Carry(t.Context(), ln); err != nil {
		t.Fatalf("Carry: %v", err)
	}

	// THE FIRST'S GUEST, AS ITS KERNEL NFS CLIENT DIALS: from a reserved port.
	if err := echoes(t, firstGuest, 711, home); err != nil {
		t.Fatalf("the first workspace's guest was not carried to its mount target: %v", err)
	}

	// FROM AN UNRESERVED PORT, which any process in the guest can bind: taken, and closed unread.
	// The deadline is a guard: the tunnel's close ends the read at once, and a read that waits
	// it out is a connection left open.
	if c, err := dialFrom(t.Context(), firstGuest, 0, home); err != nil {
		t.Errorf("the first workspace's guest could not reach its listener from an unreserved port: %v", err)
	} else {
		if err := c.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
			t.Fatal(err)
		}

		// A WRITE THE CLOSE OUTRAN fails as the read would: the connection is ended.
		_, err := c.Write([]byte("hello\n"))

		line := ""
		if err == nil {
			line, err = bufio.NewReader(c).ReadString('\n')
		}

		switch {
		case err == nil:
			t.Errorf("a connection from an unreserved port was carried: it answered %q", line)
		case !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) && !errors.Is(err, syscall.EPIPE):
			t.Errorf("a connection from an unreserved port was not closed by the tunnel: its read ended %v", err)
		}

		_ = c.Close()
	}

	if got := waitRefused(tFirst, 1); got != 1 {
		t.Errorf("the tunnel refused %d connections, want the unreserved one", got)
	}

	// THE SECOND'S GUEST, TO THE SAME GATEWAY: its own namespace's, which holds no listener.
	if c, err := dialFrom(t.Context(), secondGuest, 712, home); !errors.Is(err, syscall.ECONNREFUSED) {
		if c != nil {
			_ = c.Close()
		}

		t.Errorf("the second workspace's guest dialling the gateway = %v, want it refused", err)
	}

	// A NAMESPACE WITH A ROUTE INTO THE FIRST'S, through a device that is not its guest's: the
	// route reaches the first's namespace, as a listener there bound to no device shows, and
	// the home's listener refuses it.
	open, err := listenIn(t.Context(), first, netip.AddrPortFrom(gateway, 2050))
	if err != nil {
		t.Fatalf("listen in the first workspace's namespace on no device: %v", err)
	}

	t.Cleanup(func() { _ = open.Close() })

	if c, err := dialFrom(t.Context(), elsewhere, 713, netip.AddrPortFrom(gateway, 2050)); err != nil {
		t.Fatalf("the routed namespace does not reach the first workspace's namespace at all: %v", err)
	} else {
		_ = c.Close()
	}

	if c, err := dialFrom(t.Context(), elsewhere, 714, home); !errors.Is(err, syscall.ECONNREFUSED) {
		if c != nil {
			_ = c.Close()
		}

		t.Errorf("a namespace routed into the first's, on another of its devices = %v, want it refused", err)
	}

	// THE FIRST'S GUEST, ROUTED TO ANOTHER OF ITS NAMESPACE'S ADDRESSES, on its own device.
	ipIn(t, firstGuest, "route", "add", "10.99.0.0/30", "via", gateway.String())

	other := netip.AddrPortFrom(netip.MustParseAddr("10.99.0.1"), workspacenet.HomePort)
	if c, err := dialFrom(t.Context(), firstGuest, 715, other); !errors.Is(err, syscall.ECONNREFUSED) {
		if c != nil {
			_ = c.Close()
		}

		t.Errorf("the first workspace's guest at another of its namespace's addresses = %v, want it refused", err)
	}

	// AND ONCE THE SECOND HAS A TUNNEL OF ITS OWN, its guest reaches that one's mount target alone.
	lnSecond, err := second.ListenHome(t.Context(), "wb", gateway)
	if err != nil {
		t.Fatalf("ListenHome in the second workspace's namespace: %v", err)
	}

	t.Cleanup(func() { _ = lnSecond.Close() })

	mSecond := newMountTarget(t, identity().ServerName())

	if err := testTunnel(t, mSecond, true).Carry(t.Context(), lnSecond); err != nil {
		t.Fatalf("Carry the second: %v", err)
	}

	if err := echoes(t, secondGuest, 716, home); err != nil {
		t.Fatalf("the second workspace's guest was not carried to its own mount target: %v", err)
	}

	if a, b := seen(mFirst), seen(mSecond); a != 1 || b != 1 {
		t.Errorf("the first mount target saw %d connections and the second %d, want each its own guest's one", a, b)
	}
}

// namespace is a new network namespace with its loopback up, closed at the test's end.
func namespace(t *testing.T) *workspacenet.Namespace {
	t.Helper()

	ns, err := workspacenet.Create()
	if err != nil {
		t.Fatalf("make a network namespace: %v", err)
	}

	t.Cleanup(func() { _ = ns.Close() })

	ipIn(t, ns, "link", "set", "lo", "up")

	return ns
}

// ipIn runs ip in ns, from a command forked on the namespace's own thread.
func ipIn(t *testing.T, ns *workspacenet.Namespace, args ...string) {
	t.Helper()

	var out []byte

	err := ns.Do(func() error {
		var err error

		out, err = exec.CommandContext(t.Context(), "ip", args...).CombinedOutput()

		return err
	})
	if err != nil {
		t.Fatalf("ip %s: %v: %s", strings.Join(args, " "), err, out)
	}
}

// link joins a and b by a veth, aDev with aAddr in a and bDev with bAddr in b, both up.
func link(t *testing.T, a *workspacenet.Namespace, aDev, aAddr string, b *workspacenet.Namespace, bDev,
	bAddr string,
) {
	t.Helper()

	ipIn(t, a, "link", "add", aDev, "type", "veth", "peer", "name", bDev, "netns", b.Path())
	ipIn(t, a, "addr", "add", aAddr, "dev", aDev)
	ipIn(t, a, "link", "set", aDev, "up")
	ipIn(t, b, "addr", "add", bAddr, "dev", bDev)
	ipIn(t, b, "link", "set", bDev, "up")
}

// dialFrom connects to to from inside ns, from port (0 for an unreserved one the kernel picks).
func dialFrom(ctx context.Context, ns *workspacenet.Namespace, port int, to netip.AddrPort) (net.Conn, error) {
	var conn net.Conn

	err := ns.Do(func() error {
		var err error

		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		// THE SOCKET IS MADE ON THIS THREAD, IN THE NAMESPACE.
		d := net.Dialer{LocalAddr: &net.TCPAddr{Port: port}}
		conn, err = d.DialContext(ctx, "tcp4", to.String())

		return err
	})

	return conn, err
}

// listenIn listens on at in ns, bound to no device.
func listenIn(ctx context.Context, ns *workspacenet.Namespace, at netip.AddrPort) (net.Listener, error) {
	var ln net.Listener

	err := ns.Do(func() error {
		var err error

		// THE SOCKET IS MADE ON THIS THREAD, IN THE NAMESPACE.
		var lc net.ListenConfig

		ln, err = lc.Listen(ctx, "tcp4", at.String())

		return err
	})
	if err != nil {
		return nil, err
	}

	// TAKEN AND CLOSED, so the dial that reaches it completes.
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			_ = c.Close()
		}
	}()

	return ln, nil
}

// echoes says a line written from ns's reserved port came back from a mount target.
func echoes(t *testing.T, ns *workspacenet.Namespace, port int, to netip.AddrPort) error {
	t.Helper()

	c, err := dialFrom(t.Context(), ns, port, to)
	if err != nil {
		return err
	}

	defer func() { _ = c.Close() }()

	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}

	if _, err := c.Write([]byte("hello\n")); err != nil {
		return err
	}

	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		return err
	}

	if line != "echo hello\n" {
		return errors.New("the mount target answered another line")
	}

	return nil
}

// waitRefused waits up to five seconds for the tunnel to have refused want connections, and
// answers how many it had: the refusal is counted after the accept, on the tunnel's loop.
func waitRefused(tun *Tunnel, want int) int {
	deadline := time.Now().Add(5 * time.Second)

	for tun.Refused() < want && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}

	return tun.Refused()
}

// seen is how many connections reached m with the tunnel's credential.
func seen(m *mountTarget) int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return len(m.seen)
}
