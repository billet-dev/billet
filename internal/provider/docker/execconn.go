package docker

import (
	"errors"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

// execConn is a `docker exec` of a dial as the net.Conn the node's engine calls ask for: what is
// written is the exec's input and what is read its output, each a pipe that carries deadlines,
// a passed one answering os.ErrDeadlineExceeded. Closing it ends its input, which ends the dial in
// the container (a killed exec client would not, measured 2026-12-13), and reaps the client,
// killed if it has not ended within devExecLinger.
type execConn struct {
	cmd *exec.Cmd
	in  *os.File
	out *os.File
	log *slog.Logger

	closeIn    sync.Once
	close      sync.Once
	halfClosed atomic.Bool
}

var _ net.Conn = (*execConn)(nil)

func newExecConn(cmd *exec.Cmd, in, out *os.File, log *slog.Logger) *execConn {
	return &execConn{cmd: cmd, in: in, out: out, log: log}
}

func (c *execConn) Read(p []byte) (int, error)  { return c.out.Read(p) }
func (c *execConn) Write(p []byte) (int, error) { return c.in.Write(p) }

// CloseWrite tells the engine nothing more comes, as a socket's half-close does.
func (c *execConn) CloseWrite() error {
	var err error

	c.closeIn.Do(func() {
		c.halfClosed.Store(true)
		err = c.in.Close()
	})

	return err
}

// Close ends the dial: its input closed, then its output, and its client reaped, in the
// background, killed past its bound.
func (c *execConn) Close() error {
	var err error

	c.close.Do(func() {
		err = errors.Join(c.CloseWrite(), c.out.Close())

		go c.reap()
	})

	return err
}

// reap waits for the dial's client to end, killing it past devExecLinger.
func (c *execConn) reap() {
	done := make(chan error, 1)

	go func() { done <- c.cmd.Wait() }()

	t := time.NewTimer(devExecLinger)
	defer t.Stop()

	select {
	case err := <-done:
		if err != nil {
			c.log.Debug("a dev browser's dial ended", "error", err)
		}
	case <-t.C:
		if err := c.cmd.Process.Kill(); err != nil {
			c.log.Warn("a dev browser's dial outlived its bound and could not be killed", "error", err)
		}

		<-done
	}
}

func (c *execConn) LocalAddr() net.Addr  { return execAddr{} }
func (c *execConn) RemoteAddr() net.Addr { return execAddr{} }

// SetDeadline sets both halves', the input's once closed by CloseWrite asking nothing: a closed
// file's deadline answers poll's own error, which no os error names.
func (c *execConn) SetDeadline(t time.Time) error {
	var in error
	if !c.halfClosed.Load() {
		in = c.in.SetWriteDeadline(t)
	}

	return errors.Join(in, c.out.SetReadDeadline(t))
}

func (c *execConn) SetReadDeadline(t time.Time) error  { return c.out.SetReadDeadline(t) }
func (c *execConn) SetWriteDeadline(t time.Time) error { return c.in.SetWriteDeadline(t) }

// execAddr is an exec's address, which names nothing.
type execAddr struct{}

func (execAddr) Network() string { return "docker-exec" }
func (execAddr) String() string  { return "docker-exec" }
