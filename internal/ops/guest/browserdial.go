package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"syscall"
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

	// THE ENGINE'S SIDE, copied out until it ends.
	out := make(chan error, 1)

	go func() {
		_, err := io.Copy(env.Stdout, conn)
		out <- err
	}()

	// NOTHING IS WRITTEN TO THE CALLER ONCE THE DIAL HAS RETURNED: the connection is closed, which
	// ends the engine's copy, and that copy is waited for, unless it was already.
	outEnded := false

	defer func() {
		_ = conn.Close()

		if !outEnded {
			<-out
		}
	}()

	// THE CALLER'S SIDE, copied in until it ends: then the engine is told no more comes.
	in := make(chan error, 1)

	go func() {
		_, err := io.Copy(conn, env.Stdin)
		in <- errors.Join(err, conn.CloseWrite())
	}()

	select {
	case err := <-out:
		outEnded = true

		return copied(err)
	case <-ctx.Done():
		return nil
	case err := <-in:
		// THE ENGINE'S LAST WORD STILL REACHES THE CALLER, even when the caller's side failed
		// because the engine stopped reading it: a refusal it sends mid-transfer is the answer.
		t := time.NewTimer(linger)
		defer t.Stop()

		var ended error

		select {
		case e := <-out:
			outEnded, ended = true, copied(e)
		case <-t.C:
		case <-ctx.Done():
		}

		if err != nil {
			return errors.Join(fmt.Errorf("billet guest browser dial: the caller's side: %w", err), ended)
		}

		return ended
	}
}

// copied is how the engine's side ended: its end, its connection closed, or its reset is no
// failure. A Unix socket's reset is its peer closing with what was sent it unread, which is how an
// engine that refuses mid-transfer ends.
func copied(err error) error {
	if err == nil || errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) {
		return nil
	}

	return fmt.Errorf("billet guest browser dial: the engine's side: %w", err)
}
