package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"time"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/guestbrowser"
)

// dialLinger is how long a dial waits, once its standard input has ended, for the engine to end
// its side: what it says after the caller's last word still reaches the caller, and a side the
// engine keeps open ends the dial anyway.
const dialLinger = 10 * time.Second

// freshSockets are the names a dial may reach, the fresh engine's four and nothing else.
var freshSockets = map[string]bool{
	guestbrowser.FreshControlSocket: true, guestbrowser.FreshCDPSocket: true,
	guestbrowser.FreshViewSocket: true, guestbrowser.FreshInputSocket: true,
}

// browserDial is `billet guest browser dial NAME`, which a dev-docker node runs in a fresh
// container's guest through `docker exec` (#1031): its standard input and output joined to one of
// the fresh engine's sockets, and nothing read. It ends when its standard input ends, since a
// killed exec client ends a process only through its input (measured 2026-12-13), lingering a
// moment for what the engine still says, or when the engine ends its side.
func browserDial(ctx context.Context, env cli.Env, args []string) error {
	return dialSocket(ctx, env, args, guestbrowser.FreshSocketDir, dialLinger)
}

// dialSocket is browserDial, in dir, lingering linger.
func dialSocket(ctx context.Context, env cli.Env, args []string, dir string, linger time.Duration) error {
	fs := cli.NewFlagSet("billet guest browser dial", env.Stdout)

	name, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	if !freshSockets[name] {
		return fmt.Errorf("usage: billet guest browser dial %s|%s|%s|%s", guestbrowser.FreshControlSocket,
			guestbrowser.FreshCDPSocket, guestbrowser.FreshViewSocket, guestbrowser.FreshInputSocket)
	}

	c, err := (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(dir, name))
	if err != nil {
		return fmt.Errorf("billet guest browser dial: the engine's %s: %w", name, err)
	}

	conn, ok := c.(*net.UnixConn)
	if !ok {
		_ = c.Close()

		return fmt.Errorf("billet guest browser dial: the engine's %s is no Unix socket", name)
	}

	defer func() { _ = conn.Close() }()

	// THE ENGINE'S SIDE, copied out until it ends.
	out := make(chan error, 1)

	go func() {
		_, err := io.Copy(env.Stdout, conn)
		out <- err
	}()

	// THE CALLER'S SIDE, copied in until it ends: then the engine is told no more comes.
	in := make(chan error, 1)

	go func() {
		_, err := io.Copy(conn, env.Stdin)
		in <- errors.Join(err, conn.CloseWrite())
	}()

	select {
	case err := <-out:
		return copied(err)
	case <-ctx.Done():
		return nil
	case err := <-in:
		if err != nil {
			return fmt.Errorf("billet guest browser dial: the caller's side: %w", err)
		}
	}

	t := time.NewTimer(linger)
	defer t.Stop()

	select {
	case err := <-out:
		return copied(err)
	case <-t.C:
		return nil
	case <-ctx.Done():
		return nil
	}
}

// copied is how the engine's side ended: its end, or its connection closed, is no failure.
func copied(err error) error {
	if err == nil || errors.Is(err, net.ErrClosed) {
		return nil
	}

	return fmt.Errorf("billet guest browser dial: the engine's side: %w", err)
}
