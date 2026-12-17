// Package gueststack is what a workspace's guest says became of its application's stack (#518):
// the record `billet guest golden start` writes at StatusPath, which the guest's agent-state
// service answers its node with (guestagentstate.RequestStack), and the control plane reads
// strictly and bounded, shown labelled the guest's. It decides nothing.
package gueststack

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/regularfile"
)

// StatusPath is where a workspace's start writes what became of its stack.
const StatusPath = "/run/billet/stack.json"

// The states a stack is said to be in.
const (
	StateStarting  = "starting"
	StateHealthy   = "healthy"
	StateUnhealthy = "unhealthy"
	StateFailed    = "failed"
	StateTimedOut  = "timed_out"
	// StateNotStarted is the service's answer for a guest that recorded no stack: its start
	// has not begun, or its image records none. golden start never writes it.
	StateNotStarted = "not_started"
)

// The bounds a record is held to: its services (a declaration's own bound), the containers no
// service declares, how long a start may say it took, and a start's output.
const (
	MaxServices      = 64
	MaxUndeclared    = 64
	MaxStartLines    = 20
	MaxStartLineSize = 512
	MaxStartOutput   = 4096
	maxSeconds       = 2 * 60 * 60
	// MaxLine bounds one record's line: its services and their states, the undeclared, and a
	// start's output, each of whose 4 KiB may grow escaped.
	MaxLine = 24 << 10
)

// Record is what became of a workspace's stack: its state, each declared service's, every
// container of the project no service declares, how long the start took and when it began, and
// for a stack that did not come up healthy, what became of start.argv's unit.
type Record struct {
	State      string            `json:"state"`
	Services   map[string]string `json:"services,omitempty"`
	Undeclared []string          `json:"undeclared,omitempty"`
	// Seconds is how long the start took, from its beginning to what it says, and Began when it
	// began (RFC 3339, the guest's clock), so a starting record a start that died left is told
	// from one under way.
	Seconds float64 `json:"seconds"`
	Began   string  `json:"began,omitempty"`
	// Start is what became of start.argv's unit, for a stack that did not come up healthy: the
	// guest's word.
	Start *StartOutcome `json:"start,omitempty"`
}

// StartOutcome is what became of start.argv's unit (#518): systemd's result for it and how its
// main process ended, empty where it could not be told; whether the start stopped it at its
// bound, could not prove it stopped, or left it running; and the last lines it wrote, as its
// journal holds them, bounded.
type StartOutcome struct {
	Result  string `json:"result,omitempty"`
	Exit    string `json:"exit,omitempty"`
	Stopped bool   `json:"stopped,omitempty"`
	// StopUnproved is a stop the start asked of a unit that could not then be proved stopped.
	StopUnproved bool `json:"stop_unproved,omitempty"`
	// Running is a unit the start left running at its bound: one that made a checkout service,
	// which may be the workspace's application.
	Running bool     `json:"running,omitempty"`
	Output  []string `json:"output,omitempty"`
}

// ErrMalformed is a record or an answer that is not one this package reads.
var ErrMalformed = errors.New("gueststack: the guest's answer is not a stack's record")

// ErrNoRecord is a guest that recorded no stack.
var ErrNoRecord = errors.New("gueststack: no stack is recorded")

var (
	// serviceRule is a compose service's name as compose takes one.
	serviceRule = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)
	// resultRule is a systemd result's word.
	resultRule = regexp.MustCompile(`^[a-z][a-z-]{0,31}$`)
	// exitRule is how a main process ended, as the start says it.
	exitRule = regexp.MustCompile(`^(?:status|signal) \d{1,3}$`)
)

// Check refuses a record this package does not read: a state outside the closed set, a service
// or a container past its bound or not named as compose names one, a service in a state no
// service is in, a time out of its range, or a start whose words are not its own grammar's.
func (r Record) Check() error {
	switch r.State {
	case StateStarting, StateHealthy, StateUnhealthy, StateFailed, StateTimedOut, StateNotStarted:
	default:
		return fmt.Errorf("%w: a state that is none of a stack's", ErrMalformed)
	}

	if len(r.Services) > MaxServices || len(r.Undeclared) > MaxUndeclared {
		return fmt.Errorf("%w: more services or containers than a record holds", ErrMalformed)
	}

	for name, state := range r.Services {
		if !serviceRule.MatchString(name) || (state != StateHealthy && state != StateUnhealthy && state != StateStarting) {
			return fmt.Errorf("%w: a service named or said as no service is", ErrMalformed)
		}
	}

	for _, name := range r.Undeclared {
		if !serviceRule.MatchString(name) {
			return fmt.Errorf("%w: a container named as no service is", ErrMalformed)
		}
	}

	if r.Seconds < 0 || r.Seconds > maxSeconds {
		return fmt.Errorf("%w: a start that took no time it could", ErrMalformed)
	}

	if r.Began != "" {
		if _, err := time.Parse(time.RFC3339, r.Began); err != nil {
			return fmt.Errorf("%w: a beginning that is no time", ErrMalformed)
		}
	}

	if r.Start == nil {
		return nil
	}

	// AS ITS WRITER SAYS IT: a start's end only of a stack not brought up healthy, its bound's
	// stop or its leaving it running only of one its bound ran out on.
	switch {
	case r.State != StateUnhealthy && r.State != StateFailed && r.State != StateTimedOut:
		return fmt.Errorf("%w: a start's end said of a stack that has none", ErrMalformed)
	case r.State != StateTimedOut && (r.Start.Stopped || r.Start.StopUnproved || r.Start.Running):
		return fmt.Errorf("%w: a start stopped at a bound its stack did not reach", ErrMalformed)
	}

	return r.Start.check()
}

func (o *StartOutcome) check() error {
	switch {
	case o.Result != "" && !resultRule.MatchString(o.Result):
		return fmt.Errorf("%w: a start's result that is no systemd result", ErrMalformed)
	case o.Exit != "" && !exitRule.MatchString(o.Exit):
		return fmt.Errorf("%w: a start's exit that is none", ErrMalformed)
	case len(o.Output) > MaxStartLines:
		return fmt.Errorf("%w: more of a start's output than a record holds", ErrMalformed)
	case (o.Stopped && o.StopUnproved) || (o.Running && (o.Stopped || o.StopUnproved)):
		return fmt.Errorf("%w: a start said both stopped and not", ErrMalformed)
	case (o.Running || o.StopUnproved) && (o.Result != "" || o.Exit != ""):
		return fmt.Errorf("%w: a start said running and how it ended", ErrMalformed)
	}

	total := 0

	for _, line := range o.Output {
		if len(line) > MaxStartLineSize || !utf8.ValidString(line) || CleanLine(line) != line {
			return fmt.Errorf("%w: a line of a start's output that is not one", ErrMalformed)
		}

		total += len(line)
	}

	if total > MaxStartOutput {
		return fmt.Errorf("%w: more of a start's output than a record holds", ErrMalformed)
	}

	return nil
}

// CleanLine is line as a record keeps it: valid UTF-8, a tab kept, and every other character
// that prints nothing (a control, a format or bidi mark that would reorder what is shown after
// it, a line or paragraph separator) replaced.
func CleanLine(line string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || (r >= 0x20 && r != 0x7f && (r < 0x80 || r >= 0xa0) && !unicode.Is(unicode.Cf, r) &&
			r != '\u2028' && r != '\u2029') {
			return r
		}

		return '�'
	}, strings.ToValidUTF8(line, "�"))
}

// BoundOutput is lines as a record keeps them: the last MaxStartLines, each cleaned
// (CleanLine) and cut on a character's boundary to at most MaxStartLineSize bytes, and the latest
// of them within MaxStartOutput bytes together.
func BoundOutput(lines []string) []string {
	if len(lines) > MaxStartLines {
		lines = lines[len(lines)-MaxStartLines:]
	}

	out := make([]string, 0, len(lines))
	total := 0

	for i := len(lines) - 1; i >= 0; i-- {
		line := CleanLine(lines[i])

		if len(line) > MaxStartLineSize {
			line = strings.ToValidUTF8(line[:MaxStartLineSize], "")
		}

		if total+len(line) > MaxStartOutput {
			break
		}

		total += len(line)
		out = append(out, line)
	}

	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}

	return out
}

// Fit is r as a record holds it: a container's service name outside a service's grammar left
// out, a result or an exit outside its own left unsaid, a time outside its range at its edge,
// and the start's output bound again. What a start learned from the host is held to no grammar
// before now, and a record its writer refused would leave the one before it standing.
func (r Record) Fit() Record {
	if len(r.Undeclared) > 0 {
		kept := make([]string, 0, len(r.Undeclared))

		for _, name := range r.Undeclared {
			if serviceRule.MatchString(name) && len(kept) < MaxUndeclared {
				kept = append(kept, name)
			}
		}

		r.Undeclared = kept
	}

	r.Seconds = min(max(r.Seconds, 0), maxSeconds)

	if r.Start != nil {
		start := *r.Start
		if !resultRule.MatchString(start.Result) {
			start.Result = ""
		}

		if !exitRule.MatchString(start.Exit) {
			start.Exit = ""
		}

		start.Output = BoundOutput(start.Output)
		r.Start = &start
	}

	return r
}

// Encode is r's one line, newline-terminated, written as its words are (nothing HTML-escaped,
// so a line of output holding <, > or & never grows past its bound), or an error for a record
// Check refuses.
func (r Record) Encode() ([]byte, error) {
	if err := r.Check(); err != nil {
		return nil, err
	}

	var buf bytes.Buffer

	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(r); err != nil {
		return nil, fmt.Errorf("gueststack: encode: %w", err)
	}

	if buf.Len() > MaxLine+1 {
		return nil, fmt.Errorf("%w: %d bytes, more than %d", ErrMalformed, buf.Len()-1, MaxLine)
	}

	return buf.Bytes(), nil
}

// decode reads one record's line strictly: one JSON object naming only a record's members, that
// Check accepts, and whose encoding is the line itself, so nothing a decoder would read the same
// while it says something else is taken.
func decode(line []byte) (Record, error) {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()

	var r Record
	if err := dec.Decode(&r); err != nil {
		return Record{}, fmt.Errorf("%w: it is not one JSON record", ErrMalformed)
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Record{}, fmt.Errorf("%w: it holds more than one JSON value", ErrMalformed)
	}

	canonical, err := r.Encode()
	if err != nil {
		return Record{}, err
	}

	if !bytes.Equal(bytes.TrimSuffix(canonical, []byte("\n")), line) {
		return Record{}, fmt.Errorf("%w: it is not a record's own encoding", ErrMalformed)
	}

	return r, nil
}

// ReadAnswer reads one record from r: one line of at most MaxLine bytes that decode accepts, and
// then the end of the stream, since the service answers once and closes. Anything else is
// ErrMalformed or the stream's own error, could-not-tell either way, and its words quote nothing
// the guest wrote. The caller bounds the time.
func ReadAnswer(r io.Reader) (Record, error) {
	br := bufio.NewReaderSize(r, 4<<10)

	var line []byte

	for {
		b, err := br.ReadByte()
		if err != nil {
			return Record{}, fmt.Errorf("gueststack: read the answer: %w", err)
		}

		if b == '\n' {
			break
		}

		if len(line) >= MaxLine {
			return Record{}, fmt.Errorf("%w: a line longer than %d bytes", ErrMalformed, MaxLine)
		}

		line = append(line, b)
	}

	rec, err := decode(line)
	if err != nil {
		return Record{}, err
	}

	switch _, err := br.ReadByte(); {
	case err == nil:
		return Record{}, fmt.Errorf("%w: it is followed by more", ErrMalformed)
	case !errors.Is(err, io.EOF):
		return Record{}, fmt.Errorf("gueststack: read the answer's end: %w", err)
	}

	return rec, nil
}

// WriteStatus records r at path, whole or not at all, through billet's one durable install:
// written beside it and renamed into place, readable by the workspace's account and its tools.
func WriteStatus(path string, r Record) error {
	line, err := r.Encode()
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := (durablefile.Installer{}).MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("gueststack: make %s: %w", dir, err)
	}

	_, err = durablefile.Installer{}.Install(dir, filepath.Base(path), 0o644, func(w io.Writer) error {
		_, err := w.Write(line)

		return err
	})
	if err != nil {
		return fmt.Errorf("gueststack: write the record: %w", err)
	}

	return nil
}

// ReadStatus reads the record at path for the service's answer, through billet's one open of a
// regular file (no link followed, no FIFO waited on), of at most one line that decode accepts.
// An absent record is ErrNoRecord; one that is not a regular file is neither absent nor
// malformed: could-not-tell.
func ReadStatus(path string) (Record, error) {
	raw, err := regularfile.ReadFile(path, MaxLine+2, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Record{}, ErrNoRecord
	case errors.Is(err, regularfile.ErrTooLarge):
		return Record{}, fmt.Errorf("%w: the record is past its bound", ErrMalformed)
	case err != nil:
		return Record{}, fmt.Errorf("gueststack: read the record: %w", err)
	}

	line, ok := bytes.CutSuffix(raw, []byte("\n"))
	if !ok || bytes.IndexByte(line, '\n') >= 0 {
		return Record{}, fmt.Errorf("%w: the record is not one line", ErrMalformed)
	}

	return decode(line)
}
