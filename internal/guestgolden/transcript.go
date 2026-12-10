package guestgolden

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"sync"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
)

// TranscriptPath is where a failed build's guest keeps what its build said: root's alone,
// read by its hold, and never written for a build that built, so no golden carries one.
const TranscriptPath = "/var/lib/billet/golden-build.log"

// MaxTranscript bounds what a build keeps of what it said: its last bytes, which hold the
// step it failed at and what that step said.
const MaxTranscript = 64 << 10

// FailedStepLinesMax is how much of the failed step's own words a transcript keeps beside
// its final line (#1875): at most this many of the step's last lines, and at most
// FailedStepLinesBytes of them. The diagnosis that follows a failure (compose logs, ps)
// can push the failed step's own error lines above the hold's answered tail; these lines
// are re-written after the final line so the step's own words survive whatever the
// diagnosis adds.
const (
	FailedStepLinesMax   = 10
	FailedStepLinesBytes = 2 << 10
)

// Transcript is what a build said as it ran, its own steps and what the programs it ran wrote
// to their error streams, the warm-up's output among them, keeping its last MaxTranscript
// bytes. It is the guest's word, shown to whoever reads the golden's failure, and decides
// nothing. A nil Transcript keeps nothing.
type Transcript struct {
	mu   sync.Mutex
	buf  []byte
	over bool
	// step is the step begun last, and failedAt the one a failure was marked at (MarkFailed): what
	// the build's last line names, since a failure's diagnosis begins steps of its own after it.
	step, failedAt string
	// stepStart is where the step begun last began in buf (its "== step" header), and
	// failedStart where the step a failure was marked at began: the failed step's own
	// lines are the ones written between its header and the mark.
	stepStart, failedStart int
	// failedLines is the failed step's own last lines, taken when the failure was marked
	// (MarkFailed), before any diagnosis begins writing.
	failedLines []byte
}

// Write appends p, keeping the transcript's last MaxTranscript bytes.
func (t *Transcript) Write(p []byte) (int, error) {
	if t == nil {
		return len(p), nil
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	t.buf = append(t.buf, p...)

	if extra := len(t.buf) - MaxTranscript; extra > 0 {
		t.buf = append(t.buf[:0], t.buf[extra:]...)
		t.over = true
		// The step boundaries move with the bytes let go; one already let go
		// restarts at the buffer's start, so a mark still takes what remains.
		t.stepStart = max(0, t.stepStart-extra)
		t.failedStart = max(0, t.failedStart-extra)
	}

	return len(p), nil
}

// Step marks the start of one of the build's steps.
func (t *Transcript) Step(format string, args ...any) {
	if t == nil {
		return
	}

	step := fmt.Sprintf(format, args...)

	t.mu.Lock()
	// Where this step begins in the buffer, before its header is written: what the
	// failed step wrote is measured from here. A buffer already let go (over) makes
	// the offset meaningless, so it is kept in range by the trim in Write.
	t.stepStart = len(t.buf)
	t.step = step
	t.mu.Unlock()

	_, _ = fmt.Fprintf(t, "== %s\n", step)
}

// MarkFailed marks the step begun last as the one the build failed at, before anything is begun
// to diagnose it; the first mark stands. It also takes the failed step's own last lines —
// at most FailedStepLinesMax lines and FailedStepLinesBytes, from what the step itself
// wrote after its header — before the diagnosis adds lines of its own (#1875).
func (t *Transcript) MarkFailed() {
	if t == nil {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.failedAt == "" {
		t.failedAt = t.step
		t.failedStart = t.stepStart
		t.failedLines = lastLines(t.buf[t.failedStart:], FailedStepLinesMax, FailedStepLinesBytes)
	}
}

// FailedStepLines is the failed step's own last lines, taken at MarkFailed, or nil where
// no failure was marked: what the transcripts' final line is followed by, so the step's
// own words survive the diagnosis whatever it adds.
func (t *Transcript) FailedStepLines() []byte {
	if t == nil {
		return nil
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	return append([]byte(nil), t.failedLines...)
}

// lastLines is the last maxLines complete lines of b, at most maxBytes of them: a partial
// first line left by the byte bound is let go, and the step's own "== step" header line
// is not the step's words, so it never counts among them.
func lastLines(b []byte, maxLines, maxBytes int) []byte {
	lines := bytes.SplitAfter(b, []byte("\n"))
	// bytes.SplitAfter leaves a trailing empty chunk for a final newline; drop it.
	if n := len(lines); n > 0 && len(lines[n-1]) == 0 {
		lines = lines[:n-1]
	}

	if len(lines) > 0 && bytes.HasPrefix(lines[0], []byte("== ")) {
		lines = lines[1:]
	}

	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}

	out := bytes.Join(lines, nil)

	for len(out) > maxBytes && len(lines) > 1 {
		lines = lines[1:]
		out = bytes.Join(lines, nil)
	}

	if len(out) > maxBytes {
		// One line longer than the bound alone: keep its last maxBytes. The line
		// may end mid-rune; it is a transcript, not a formatted answer.
		out = out[len(out)-maxBytes:]
	}

	return out
}

// FailedAt is the step the build failed at: the one marked, or else the step begun last.
func (t *Transcript) FailedAt() string {
	if t == nil {
		return ""
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.failedAt != "" {
		return t.failedAt
	}

	return t.step
}

// Bytes is what the transcript keeps, marked where earlier bytes were let go.
func (t *Transcript) Bytes() []byte {
	if t == nil {
		return nil
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	out := make([]byte, 0, len(t.buf)+32)
	if t.over {
		out = append(out, "== (earlier output let go)\n"...)
	}

	return append(out, t.buf...)
}

type transcriptKey struct{}

// WithTranscript is ctx carrying t, which the build's steps write what they run to.
func WithTranscript(ctx context.Context, t *Transcript) context.Context {
	return context.WithValue(ctx, transcriptKey{}, t)
}

// TranscriptOf is the transcript ctx carries, nil for none.
func TranscriptOf(ctx context.Context) *Transcript {
	t, _ := ctx.Value(transcriptKey{}).(*Transcript) //nolint:errcheck // a type assertion, nil for none

	return t
}

// WriteTranscript records t at path, root's alone, whole or not at all.
func WriteTranscript(path string, t *Transcript) error {
	dir := filepath.Dir(path)
	if err := (durablefile.Installer{}).MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("guestgolden: make the transcript's directory: %w", err)
	}

	raw := t.Bytes()

	_, err := durablefile.Installer{}.Install(dir, filepath.Base(path), 0o600, func(w io.Writer) error {
		_, err := w.Write(raw)

		return err
	})
	if err != nil {
		return fmt.Errorf("guestgolden: record the transcript: %w", err)
	}

	return nil
}

// ReadTranscriptTail answers the last n bytes recorded at path, none for a path that does not
// exist, and anything unread an error. BY regularfile'S ONE OPEN, following no link at the path:
// a container left running by a failed build may hold the guest's /var/lib/billet, and a FIFO or
// a link it put there would otherwise hold the hold's one connection at a time in open().
func ReadTranscriptTail(path string, n int) ([]byte, error) {
	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case errors.Is(err, regularfile.ErrNotRegular):
		return nil, errors.New("guestgolden: the transcript is not a regular file")
	case err != nil:
		return nil, fmt.Errorf("guestgolden: read the transcript: %w", err)
	}
	defer f.Close()

	if size := info.Size(); size > int64(n) {
		if _, err := f.Seek(size-int64(n), io.SeekStart); err != nil {
			return nil, fmt.Errorf("guestgolden: read the transcript: %w", err)
		}
	}

	raw, err := io.ReadAll(io.LimitReader(f, int64(n)))
	if err != nil {
		return nil, fmt.Errorf("guestgolden: read the transcript: %w", err)
	}

	return raw, nil
}
