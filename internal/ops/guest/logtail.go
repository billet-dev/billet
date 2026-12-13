package guest

import (
	"io"
	"sync"
)

// logTail keeps the last limit bytes written to it: the agent's and its engine's output, which
// the node reads on a session's log stream (microvmbridge.StreamLog), since a MicroVM's run
// writes nothing anywhere a node can read.
type logTail struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

func newLogTail(limit int) *logTail { return &logTail{limit: limit} }

// Write keeps p's end, its oldest bytes dropped past the bound; it never fails. What it holds
// grows to twice the bound before its oldest are let go, so a busy writer copies the tail once
// for every bound's worth of lines, never once a line.
func (l *logTail) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.buf = append(l.buf, p...)
	if over := len(l.buf) - l.limit; len(l.buf) > 2*l.limit {
		l.buf = append(l.buf[:0:0], l.buf[over:]...)
	}

	return len(p), nil
}

// Snapshot is a copy of the last bound's worth kept now.
func (l *logTail) Snapshot() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()

	return append([]byte(nil), l.buf[max(0, len(l.buf)-l.limit):]...)
}

// Beside is a writer that keeps what it is given, then writes it to w, and never fails: a w that
// cannot be written (a console gone) must not stop what is copied to it, or whatever writes to
// the copy blocks on its full pipe. A w that blocks still blocks it, as it did each writer
// before.
func (l *logTail) Beside(w io.Writer) io.Writer { return besideTail{tail: l, w: w} }

type besideTail struct {
	tail *logTail
	w    io.Writer
}

func (b besideTail) Write(p []byte) (int, error) {
	_, _ = b.tail.Write(p) //nolint:errcheck // it never fails
	_, _ = b.w.Write(p)    //nolint:errcheck // see Beside

	return len(p), nil
}
