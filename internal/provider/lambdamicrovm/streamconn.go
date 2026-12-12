package lambdamicrovm

import (
	"net"
	"os"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/relay/mux"
)

// streamConn is a bridge stream as the net.Conn the node's engine calls ask for: a deadline that
// passes resets the stream, cancelled, and what is read or written on it after answers
// os.ErrDeadlineExceeded. A passed deadline ends the stream, never only the call that met it,
// which is all the node's calls need (one deadline a call, nothing after it); the stream's own
// end of file and half-close are kept.
type streamConn struct {
	*mux.Stream

	mu      sync.Mutex
	read    time.Time
	write   time.Time
	timer   *time.Timer
	armed   uint64
	expired bool
	closed  bool
}

var _ net.Conn = (*streamConn)(nil)

func newStreamConn(s *mux.Stream) *streamConn { return &streamConn{Stream: s} }

func (c *streamConn) Read(p []byte) (int, error) {
	n, err := c.Stream.Read(p)

	return n, c.mapped(err)
}

func (c *streamConn) Write(p []byte) (int, error) {
	n, err := c.Stream.Write(p)

	return n, c.mapped(err)
}

// mapped is err as the deadline that ended the stream, where one did.
func (c *streamConn) mapped(err error) error {
	if err == nil {
		return nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.expired {
		return os.ErrDeadlineExceeded
	}

	return err
}

// Close ends the stream, and with it every deadline: a timer firing as it closes is superseded,
// and no deadline is armed after it.
func (c *streamConn) Close() error {
	c.mu.Lock()
	if c.timer != nil {
		c.timer.Stop()
	}

	c.armed++
	c.closed = true
	c.mu.Unlock()

	return c.Stream.Close()
}

func (c *streamConn) SetDeadline(t time.Time) error { return c.set(&t, &t) }

func (c *streamConn) SetReadDeadline(t time.Time) error { return c.set(&t, nil) }

func (c *streamConn) SetWriteDeadline(t time.Time) error { return c.set(nil, &t) }

// set moves the deadlines asked, and arms the stream's reset at the earlier of the two; a stream
// a deadline already ended takes no other.
func (c *streamConn) set(read, write *time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	switch {
	case c.closed:
		return net.ErrClosed
	case c.expired:
		return os.ErrDeadlineExceeded
	}

	if read != nil {
		c.read = *read
	}

	if write != nil {
		c.write = *write
	}

	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}

	// A TIMER STOPPED TOO LATE fires for its own arming alone, which any later setting, a cleared
	// deadline among them, supersedes.
	c.armed++
	armed := c.armed

	at := earliest(c.read, c.write)
	if at.IsZero() {
		return nil
	}
	c.timer = time.AfterFunc(time.Until(at), func() { c.expire(armed) })

	return nil
}

func (c *streamConn) expire(armed uint64) {
	c.mu.Lock()
	if armed != c.armed {
		c.mu.Unlock()

		return
	}

	c.expired = true
	c.mu.Unlock()

	c.Reset(mux.ResetCancelled)
}

// earliest is the earlier of two deadlines, a zero one being none.
func earliest(a, b time.Time) time.Time {
	switch {
	case a.IsZero():
		return b
	case b.IsZero() || a.Before(b):
		return a
	default:
		return b
	}
}

// streamAddr is a bridge stream's address: the bridge, named by its stream.
type streamAddr string

func (a streamAddr) Network() string { return "microvm-bridge" }
func (a streamAddr) String() string  { return string(a) }

func (c *streamConn) LocalAddr() net.Addr  { return streamAddr("node") }
func (c *streamConn) RemoteAddr() net.Addr { return streamAddr("microvm") }
