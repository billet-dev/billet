//go:build linux

package workspacenet

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// ListenHome opens the listener a workspace's tunnel to its EFS home serves (#1178): made
// inside the namespace, bound to the guest's device and its gateway's HomePort, so only
// that guest reaches it, and only once the namespace's rules admit it (Binding.Home).
func (n *Namespace) ListenHome(ctx context.Context, device string, gateway netip.Addr) (net.Listener, error) {
	return n.listenOnGateway(ctx, device, gateway, HomePort, "the guest's home")
}

// ListenService opens the listener a runner's fork reaches the node's guest-facing service
// through (#939): made inside the namespace, bound to the guest's device and its gateway's
// port, so only that guest reaches it, and only once the namespace's rules admit it
// (Binding.Service).
func (n *Namespace) ListenService(ctx context.Context, device string, gateway netip.Addr, port uint16,
) (net.Listener, error) {
	if port == 0 || port == HomePort {
		return nil, fmt.Errorf("workspacenet: %d cannot be the guest's service port", port)
	}

	return n.listenOnGateway(ctx, device, gateway, port, "the guest's service")
}

func (n *Namespace) listenOnGateway(ctx context.Context, device string, gateway netip.Addr, port uint16,
	what string,
) (net.Listener, error) {
	if !ifaceRe.MatchString(device) {
		return nil, fmt.Errorf("workspacenet: %q cannot name a guest's device", device)
	}

	if !gateway.Is4() {
		return nil, fmt.Errorf("workspacenet: %s is not an IPv4 gateway", gateway)
	}

	var ln net.Listener

	err := n.Do(func() error {
		lc := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
			var opErr error

			if err := raw.Control(func(fd uintptr) { opErr = unix.BindToDevice(int(fd), device) }); err != nil {
				return err
			}

			return opErr
		}}

		var err error

		// THE SOCKET IS MADE ON THIS THREAD, IN THE NAMESPACE, and stays the namespace's.
		ln, err = lc.Listen(ctx, "tcp4", net.JoinHostPort(gateway.String(), strconv.Itoa(int(port))))

		return err
	})
	if err != nil {
		// A LISTENER MADE BEFORE THE THREAD FAILED TO RETURN is closed, never left bound.
		if ln != nil {
			_ = ln.Close()
		}

		return nil, fmt.Errorf("workspacenet: listen for %s on %s: %w", what, device, err)
	}

	return ln, nil
}
