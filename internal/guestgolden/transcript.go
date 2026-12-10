package guestgolden

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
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

// What a build keeps of what its failed step itself said, repeated beside its last line (#1875):
// the step's last lines, at most so many and so many bytes, so a diagnosis that follows it never
// pushes them out of the output its hold answers.
const (
	MaxStepSaidLines = 10
	MaxStepSaid      = 2 << 10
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
	// said is the last MaxStepSaid bytes written since step began, cut when they begin inside a
	// line whose start was let go; failedSaid and failedCut what they held when the failure was
	// marked, and marked whether one was.
	said, failedSaid []byte
	cut, failedCut   bool
	marked           bool
}

// Write appends p, keeping the transcript's last MaxTranscript bytes.
func (t *Transcript) Write(p []byte) (int, error) {
	if t == nil {
		return len(p), nil
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	t.appendLocked(p)
	t.sayLocked(p)

	return len(p), nil
}

// sayLocked keeps p among what the step begun last said, its last MaxStepSaid bytes; never more,
// so a long write holds no more than the bound for the rest of the build.
//
// THE BYTE LET GO LAST says whether what is kept begins inside a line: a cut just after a newline
// keeps whole lines.
func (t *Transcript) sayLocked(p []byte) {
	if len(p) >= MaxStepSaid {
		switch {
		case len(p) > MaxStepSaid:
			t.cut = p[len(p)-MaxStepSaid-1] != '\n'
		case len(t.said) > 0:
			t.cut = t.said[len(t.said)-1] != '\n'
		}

		t.said = append(t.said[:0], p[len(p)-MaxStepSaid:]...)

		return
	}

	t.said = append(t.said, p...)
	if extra := len(t.said) - MaxStepSaid; extra > 0 {
		t.cut = t.said[extra-1] != '\n'
		t.said = append(t.said[:0], t.said[extra:]...)
	}
}

// Ended says how a program the step ran ended, as a line of the step's own and no step of its
// own, so what the step said before it is still the step's when its failure is marked.
func (t *Transcript) Ended(format string, args ...any) {
	if t == nil {
		return
	}

	line := []byte("== " + fmt.Sprintf(format, args...) + "\n")

	t.mu.Lock()
	defer t.mu.Unlock()

	t.appendLocked(line)
	t.sayLocked(line)
}

// appendLocked appends p to what the transcript keeps, keeping its last MaxTranscript bytes.
func (t *Transcript) appendLocked(p []byte) {
	t.buf = append(t.buf, p...)

	if extra := len(t.buf) - MaxTranscript; extra > 0 {
		t.buf = append(t.buf[:0], t.buf[extra:]...)
		t.over = true
	}
}

// Step marks the start of one of the build's steps.
func (t *Transcript) Step(format string, args ...any) {
	if t == nil {
		return
	}

	step := fmt.Sprintf(format, args...)

	t.mu.Lock()
	defer t.mu.Unlock()

	// ITS MARK IS NONE OF WHAT IT SAID.
	t.step, t.said, t.cut = step, t.said[:0], false
	t.appendLocked([]byte("== " + step + "\n"))
}

// MarkFailed marks the step begun last as the one the build failed at, before anything is begun
// to diagnose it; the first mark stands.
func (t *Transcript) MarkFailed() {
	if t == nil {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.marked {
		t.marked, t.failedAt = true, t.step
		t.failedSaid, t.failedCut = bytes.Clone(t.said), t.cut
	}
}

// FailedSaid is the last lines the step a failure was marked at said up to its mark, at most
// MaxStepSaidLines lines within MaxStepSaid bytes; none for a failure not marked, whose step's
// words are the transcript's last already.
func (t *Transcript) FailedSaid() string {
	if t == nil {
		return ""
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.marked {
		return ""
	}

	said := t.failedSaid

	// A LINE THE BOUND CUT INTO KEEPS ITS TAIL, SAID CUT: a failed program's last line is often its
	// longest, and its ending always follows it.
	if t.failedCut {
		said = append([]byte("…"), said...)
	}

	lines := strings.Split(strings.TrimRight(string(said), "\n"), "\n")
	if len(lines) > MaxStepSaidLines {
		lines = lines[len(lines)-MaxStepSaidLines:]
	}

	out := strings.Join(lines, "\n")
	if strings.TrimSpace(out) == "" {
		return ""
	}

	return out + "\n"
}

// FailedAt is the step the build failed at: the one marked, or else the step begun last.
func (t *Transcript) FailedAt() string {
	if t == nil {
		return ""
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.marked {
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
