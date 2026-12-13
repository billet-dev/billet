//go:build linux

package guestbrowser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// The relay's bounds: the connections it carries at once (Chrome opens a few dozen; a page that
// opens more waits for Chrome's own pool), how long it waits for the forwarder to answer, and
// how often it says it refused or lost one.
const (
	maxRelayed     = 256
	relayDialBound = 5 * time.Second
	relayLogEvery  = time.Minute
)

// errRelayConfig is a MicroVM's engine without a relay it can serve: no port, one that is not a
// fixed one or is DevTools', or no forwarder's socket by an absolute, clean path.
var errRelayConfig = errors.New("guestbrowser: a MicroVM's engine has no relay it can serve")

// relayConfig refuses a MicroVM's relay its engine could not serve.
func (e *Engine) relayConfig() error {
	switch s := e.cfg.EgressSocket; {
	case !fixedPort(e.cfg.EgressPort):
		return fmt.Errorf("%w: port %d is not a fixed one below the ephemeral range", errRelayConfig, e.cfg.EgressPort)
	case e.cfg.EgressPort == e.cfg.DevToolsPort:
		return fmt.Errorf("%w: port %d is DevTools'", errRelayConfig, e.cfg.EgressPort)
	case s == "" || !filepath.IsAbs(s) || filepath.Clean(s) != s:
		return fmt.Errorf("%w: the forwarder's socket %q is no absolute, clean path", errRelayConfig, s)
	}

	return nil
}

// relayListener is the relay's listener, on the loopback of the engine's own network namespace.
func (e *Engine) relayListener(ctx context.Context) (net.Listener, error) {
	return (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(e.cfg.EgressPort)))
}

// everyLog says one thing at most once every relayLogEvery, with how many times it was not said.
type everyLog struct {
	mu      sync.Mutex
	last    time.Time
	skipped int
}

func (r *everyLog) warn(log *slog.Logger, msg string, args ...any) {
	r.mu.Lock()

	now := time.Now()
	if !r.last.IsZero() && now.Sub(r.last) < relayLogEvery {
		r.skipped++
		r.mu.Unlock()

		return
	}

	skipped := r.skipped
	r.last, r.skipped = now, 0
	r.mu.Unlock()

	log.Warn(msg, append(args, "unsaid", skipped)...)
}

// dialClass is what a failed dial of the forwarder was, from a closed set: never its text.
func dialClass(err error) string {
	switch {
	case errors.Is(err, syscall.ENOENT):
		return "absent"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.EAGAIN):
		return "busy"
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return "denied"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return "timeout"
	default:
		return "other"
	}
}

// serveRelay accepts Chrome's proxy's connections on l and joins each, byte for byte, to a new
// connection to the agent's forwarder at socket, at most limit at once (one past them is closed
// at once). The engine reads nothing of either, and neither does the forwarder, which carries
// each to the gateway after a preamble naming the session by its credential, and bounds how long
// it may sit idle; the gateway parses every request (ADR-057, microvmegress). The relay's slots
// are its own session's, which only that session can fill. A connection the forwarder does not
// take is closed. An Accept that fails is tried again a second later, as the engine's other
// listeners' are, since running out of descriptors passes. It ends when ctx does, answering nil,
// or when its listener is closed under it, answering that; either way the listener and every
// connection it joined are closed before it returns.
func serveRelay(parent context.Context, l net.Listener, socket string, limit int, log *slog.Logger) error {
	ctx, cancel := context.WithCancel(parent)

	var (
		mu         sync.Mutex
		live       = map[net.Conn]struct{}{}
		wg         sync.WaitGroup
		slots      = make(chan struct{}, limit)
		full       everyLog
		unjoined   everyLog
		unaccepted everyLog
	)

	closeAll := func() {
		_ = l.Close()

		mu.Lock()
		for c := range live {
			_ = c.Close()
		}
		mu.Unlock()
	}

	stop := context.AfterFunc(ctx, closeAll)
	defer stop()

	track := func(c net.Conn) bool {
		mu.Lock()
		defer mu.Unlock()

		if ctx.Err() != nil {
			return false
		}

		live[c] = struct{}{}

		return true
	}

	untrack := func(c net.Conn) {
		mu.Lock()
		delete(live, c)
		mu.Unlock()
	}

	lost := func(err error) {
		if ctx.Err() == nil {
			unjoined.warn(log, "the relay could not reach the forwarder, so a connection was closed", "why", dialClass(err))
		}
	}

	// ENDED FIRST, ITS LISTENER AND JOINS CLOSED HERE, then waited for: whatever ends the relay
	// closes what it joined before it waits, and before it returns.
	defer func() {
		cancel()
		closeAll()
		wg.Wait()
	}()

	for {
		in, err := l.Accept()
		if err != nil {
			if parent.Err() != nil {
				return nil
			}

			if errors.Is(err, net.ErrClosed) {
				return err
			}

			unaccepted.warn(log, "the relay could not accept a connection; trying again", "error", err)
			sleepCtx(ctx, time.Second)

			continue
		}

		select {
		case slots <- struct{}{}:
		default:
			full.warn(log, "the relay is carrying all it may, so a connection was closed")
			_ = in.Close()

			continue
		}

		wg.Go(func() {
			defer func() { <-slots }()

			relayOne(ctx, in, socket, track, untrack, lost)
		})
	}
}

// relayOne joins in to a new connection to the forwarder at socket until both directions end.
func relayOne(ctx context.Context, in net.Conn, socket string, track func(net.Conn) bool, untrack func(net.Conn),
	lost func(error),
) {
	defer func() { _ = in.Close() }()

	if !track(in) {
		return
	}

	defer untrack(in)

	dialCtx, cancel := context.WithTimeout(ctx, relayDialBound)
	out, err := (&net.Dialer{}).DialContext(dialCtx, "unix", socket)
	cancel()

	if err != nil {
		lost(err)

		return
	}

	defer func() { _ = out.Close() }()

	if !track(out) {
		return
	}

	defer untrack(out)

	done := make(chan struct{}, 2)

	pipe := func(dst, src net.Conn) {
		defer func() { done <- struct{}{} }()

		// AN END THAT FAILED, a reset among them, ends both: only a clean end is carried as one.
		if _, err := io.Copy(dst, src); err != nil {
			_ = in.Close()
			_ = out.Close()

			return
		}

		// HALF CLOSED, as the other end asked: what the far side still writes is carried.
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite() //nolint:errcheck // a connection already closed has nothing to half close
		}
	}

	go pipe(out, in)
	go pipe(in, out)

	<-done
	<-done
}
