package microvmegress

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Dialer opens a connection to the deployment's gateway. How (TLS to the gateway's own identity,
// at which address) is the provider's; the forwarder writes the preamble on what it answers and
// carries the rest. It answers within ctx, with a connection or an error, never neither, and a
// connection whose handshake, if it has one, is done or bounded by the deadline the forwarder
// sets before its preamble.
type Dialer func(ctx context.Context) (net.Conn, error)

// The forwarder's bounds: the connections it carries at once (the engine's relay holds as many),
// how long a gateway may take to take one and its preamble, how long a connection may carry
// nothing either way before it is ended, and how often it says it refused or lost one.
const (
	maxForwarded = 256
	dialBound    = 10 * time.Second
	idleBound    = 15 * time.Minute
	logEvery     = time.Minute
)

type bounds struct {
	limit int
	dial  time.Duration
	idle  time.Duration
}

// Serve accepts the engine's relayed connections on l and carries each to a new connection to
// the gateway that dial opens, after the preamble that names the session by cred, at most 256 at
// once (one past them closed at once). It reads nothing of what it carries: the gateway parses
// every request and decides where each goes (ADR-057). A connection that carries nothing either
// way for fifteen minutes is ended, as is one whose dial and preamble together take more than
// ten seconds (a preamble's write said taken is the kernel's or TLS's word, not the gateway's). A
// failure of either of its two connections, a reset among them, closes both; what reaches the
// engine's side is its connection's end. An Accept that fails is tried again a second later. It
// ends when ctx does, answering nil, or when l is closed under it, answering that; either way l
// and every connection it carries are closed before it returns.
func Serve(ctx context.Context, l net.Listener, dial Dialer, cred Credential, log *slog.Logger) error {
	return serve(ctx, l, dial, cred, log, bounds{limit: maxForwarded, dial: dialBound, idle: idleBound})
}

func serve(parent context.Context, l net.Listener, dial Dialer, cred Credential, log *slog.Logger, b bounds) error {
	preamble, err := AppendPreamble(nil, cred)
	if err != nil {
		_ = l.Close()

		return err
	}

	ctx, cancel := context.WithCancel(parent)

	var (
		mu         sync.Mutex
		live       = map[net.Conn]struct{}{}
		wg         sync.WaitGroup
		slots      = make(chan struct{}, b.limit)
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

	lost := func(why string) {
		if ctx.Err() == nil {
			unjoined.warn(log, "the forwarder could not reach the gateway, so a connection was closed", "why", why)
		}
	}

	// ENDED FIRST, ITS LISTENER AND CONNECTIONS CLOSED HERE, then waited for.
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

			unaccepted.warn(log, "the forwarder could not accept a connection; trying again", "error", err)
			sleep(ctx, time.Second)

			continue
		}

		select {
		case slots <- struct{}{}:
		default:
			full.warn(log, "the forwarder is carrying all it may, so a connection was closed")
			_ = in.Close()

			continue
		}

		wg.Go(func() {
			defer func() { <-slots }()

			forwardOne(ctx, in, dial, preamble, b, track, untrack, lost)
		})
	}
}

// forwardOne carries in to a new connection to the gateway, after the preamble, until both
// directions end or neither carries anything for b.idle.
func forwardOne(ctx context.Context, in net.Conn, dial Dialer, preamble []byte, b bounds, track func(net.Conn) bool,
	untrack func(net.Conn), lost func(string),
) {
	defer func() { _ = in.Close() }()

	if !track(in) {
		return
	}

	defer untrack(in)

	// ONE DEADLINE FOR THE DIAL AND THE PREAMBLE together.
	deadline := time.Now().Add(b.dial)

	dialCtx, cancel := context.WithDeadline(ctx, deadline)
	out, err := dial(dialCtx)
	cancel()

	switch {
	case err != nil:
		if !nilConn(out) {
			_ = out.Close()
		}

		lost(dialClass(err))

		return
	case nilConn(out):
		lost("other")

		return
	}

	defer func() { _ = out.Close() }()

	if !track(out) {
		return
	}

	defer untrack(out)

	// THE PREAMBLE FIRST AND WHOLE, within the dial's bound, before a byte of the browser's: a
	// read's deadline too, since a TLS connection's first write reads its handshake.
	if err := out.SetDeadline(deadline); err != nil {
		lost("other")

		return
	}

	if _, err := out.Write(preamble); err != nil {
		lost(dialClass(err))

		return
	}

	// NO DEADLINE LEFT OF IT: a write a read makes (TLS's answer to a key update) is never held to
	// the preamble's bound.
	if err := out.SetDeadline(time.Time{}); err != nil {
		lost("other")

		return
	}

	// THE CLOCK IS MONOTONIC: a step of the wall clock, as the guest's at its /run, neither ends
	// a quiet connection nor holds one past its bound.
	act := activity{base: time.Now()}

	done := make(chan struct{}, 2)

	pipe := func(dst, src net.Conn) {
		defer func() { done <- struct{}{} }()

		// AN END THAT FAILED, a reset or the idle bound among them, ends both: only a clean end is
		// carried as one.
		if err := copyIdle(dst, src, &act, b.idle); err != nil {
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

// activity is when either direction of a connection last carried a byte, as a monotonic duration
// since base.
type activity struct {
	base time.Time
	last atomic.Int64
}

func (a *activity) touch() { a.last.Store(int64(time.Since(a.base))) }

func (a *activity) since() time.Duration { return time.Since(a.base) - time.Duration(a.last.Load()) }

// copyIdle copies src to dst until src ends, answering nil, or until a read or a write fails,
// answering that. A read waits at most idle past the last byte either direction carried (act,
// shared by both), so a connection busy one way is never ended for the other's silence; a write
// waits at most idle for dst to take it.
func copyIdle(dst, src net.Conn, act *activity, idle time.Duration) error {
	buf := make([]byte, 32<<10)

	for {
		since := act.since()
		if since >= idle {
			return os.ErrDeadlineExceeded
		}

		if err := src.SetReadDeadline(time.Now().Add(idle - since)); err != nil {
			return err
		}

		n, err := src.Read(buf)
		if n > 0 {
			act.touch()

			if err := dst.SetWriteDeadline(time.Now().Add(idle)); err != nil {
				return err
			}

			if _, err := dst.Write(buf[:n]); err != nil {
				return err
			}

			// NO WRITE DEADLINE LEFT OF IT: a write a read makes (TLS's answer to a key update)
			// is never held to a bound this write set.
			if err := dst.SetWriteDeadline(time.Time{}); err != nil {
				return err
			}
		}

		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			return nil
		case errors.Is(err, os.ErrDeadlineExceeded):
			// THE OTHER DIRECTION MAY HAVE CARRIED SOMETHING meanwhile: the loop asks again.
		default:
			return err
		}
	}
}

// nilConn is whether c is no connection: nil, or a nil pointer inside the interface, which a
// dialer that returns a TLS dial's answer whole hands back beside its error.
func nilConn(c net.Conn) bool {
	if c == nil {
		return true
	}

	v := reflect.ValueOf(c)

	return v.Kind() == reflect.Pointer && v.IsNil()
}

// dialClass is what a failed dial of the gateway, or a failed write of its preamble, was, from
// a closed set: never its text, which may name the gateway's address.
func dialClass(err error) string {
	op, isOp := errors.AsType[*net.OpError](err)
	// WHETHER THE CHAIN HOLDS ONE, never what it says.
	_, record := errors.AsType[tls.RecordHeaderError](err) //nolint:errcheck // see above

	switch {
	case errors.Is(err, ErrGatewayIdentity):
		return "identity"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return "timeout"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "unreachable"
	case errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EACCES):
		return "denied"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "reset"
	// AN ALERT EITHER END SENT, as crypto/tls says one over TCP (an OpError whose Op names it,
	// never a tls.AlertError, which only QUIC's path wraps), or a peer that does not speak TLS.
	case isOp && (op.Op == "remote error" || op.Op == "local error"), record:
		return "tls"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "eof"
	case isOp && op.Op == "dial":
		return "dial"
	default:
		return "other"
	}
}

// sleep waits d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// everyLog says one thing at most once every logEvery, with how many times it was not said.
type everyLog struct {
	mu      sync.Mutex
	last    time.Time
	skipped int
}

func (r *everyLog) warn(log *slog.Logger, msg string, args ...any) {
	r.mu.Lock()

	now := time.Now()
	if !r.last.IsZero() && now.Sub(r.last) < logEvery {
		r.skipped++
		r.mu.Unlock()

		return
	}

	skipped := r.skipped
	r.last, r.skipped = now, 0
	r.mu.Unlock()

	log.Warn(msg, append(args, "unsaid", skipped)...)
}
