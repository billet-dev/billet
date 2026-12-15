// Package guestsetup is what a workspace's guest says became of its repository's setup
// (#1588): a workspace restored from the deployment's base golden clones its repository, then
// runs what the repository's .billet/golden.yaml declares (its compose stack as root, as the
// workspace's own Docker runs, and its warm-up and its start as the workspace's account), in
// the workspace's own network. The guest records
// the outcome at StatusPath; its agent-state service answers it to its node
// (guestagentstate.RequestSetup), and the control plane reads it through a relay stream.
//
// WHAT THE GUEST SAYS IS ITS GUEST'S WORD, from closed sets, labelled so wherever it is
// shown, and a ground for no decision: the workspace's account may become root in its
// guest and write anything. An answer the asker cannot read is could-not-tell, never a
// setup that did not run.
//
// A leaf: the standard library, durablefile and regularfile, through which the record is
// written and read.
package guestsetup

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
	"slices"

	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/regularfile"
)

// StatusPath is where the guest records what became of its setup.
const StatusPath = "/run/billet/setup.json"

// State is where a workspace's setup is, as its guest says.
type State string

const (
	// StateNotAsked is a workspace whose node did not ask for a setup: one restored from a
	// repository's own golden, or a fork.
	StateNotAsked State = "not_asked"
	// StateNoneDeclared is a repository with no .billet/golden.yaml at its commit: nothing
	// to run, which leaves setup to the person or the agent.
	StateNoneDeclared State = "none_declared"
	// StateRunning is a setup under way.
	StateRunning State = "running"
	// StateRan is a setup whose every declared step finished: its stack healthy, its
	// warm-up exited 0, and its start started.
	StateRan State = "ran"
	// StateFailed is a setup that stopped at a step, named by Reason and Step. The workspace
	// is left running whatever failed.
	StateFailed State = "failed"
)

// Reason is why a setup failed, a closed set.
type Reason string

const (
	// ReasonDeclarationRefused is a .billet/golden.yaml the rules refuse.
	ReasonDeclarationRefused Reason = "declaration_refused"
	// ReasonCheckoutUnread is a checkout whose commit or declaration could not be read.
	ReasonCheckoutUnread Reason = "checkout_unread"
	// ReasonStackFailed is a compose stack that could not be started.
	ReasonStackFailed Reason = "stack_failed"
	// ReasonStackUnhealthy is a stack a declared service of which never became healthy.
	ReasonStackUnhealthy Reason = "stack_unhealthy"
	// ReasonWarmUpFailed is a warm-up that exited other than 0.
	ReasonWarmUpFailed Reason = "warm_up_failed"
	// ReasonStartFailed is a start.argv that could not be started.
	ReasonStartFailed Reason = "start_failed"
	// ReasonTimedOut is a step past its declared bound.
	ReasonTimedOut Reason = "timed_out"
	// ReasonNotStarted is a setup its guest could not start at all.
	ReasonNotStarted Reason = "not_started"
	// ReasonStopped is a setup its guest stopped before it ended: its unit's stop or its
	// guest's shutdown, never the repository's failure nor its bound.
	ReasonStopped Reason = "stopped"
)

// States is every state a guest may say its setup is in; a record saying another is refused.
func States() []State {
	return []State{StateNotAsked, StateNoneDeclared, StateRunning, StateRan, StateFailed}
}

// Reasons is every reason a guest may say its setup failed for; a record saying another is refused.
func Reasons() []Reason {
	return []Reason{ReasonDeclarationRefused, ReasonCheckoutUnread, ReasonStackFailed, ReasonStackUnhealthy,
		ReasonWarmUpFailed, ReasonStartFailed, ReasonTimedOut, ReasonNotStarted, ReasonStopped}
}

// valid reports whether s is one of the closed vocabulary.
func (s State) valid() bool { return slices.Contains(States(), s) }

// valid reports whether r is one of the closed vocabulary.
func (r Reason) valid() bool { return slices.Contains(Reasons(), r) }

// stepRule is a step's name: a declared service's (compose's grammar, lower-case) or one of
// billet's own, warm_up and start.
var stepRule = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

// Record is what became of a workspace's setup.
type Record struct {
	State State `json:"state"`
	// Reason and Step, only beside a setup that failed, say why and where: a service of
	// the stack, or warm_up or start. Step may be empty where no one step is to blame.
	Reason Reason `json:"reason,omitempty"`
	Step   string `json:"step,omitempty"`
	// Commit is the commit the setup read its declaration at, once it read one.
	Commit string `json:"commit,omitempty"`
	// Seconds is how long the setup has taken, or took.
	Seconds float64 `json:"seconds,omitempty"`
}

// ErrMalformed is a record or an answer that is not a setup's.
var ErrMalformed = errors.New("guestsetup: the guest's answer is not a setup's record")

// commitRule is a whole commit as git names one: 40 lower-case hexadecimal digits, or 64 in a
// repository of SHA-256 objects, as guestclone holds the clone's commit.
var commitRule = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// maxSeconds bounds a setup's time: a build's longest bound and a start's, with room.
const maxSeconds = 4 * 60 * 60

// Check refuses a record no guest of billet's writes.
func (r Record) Check() error {
	if !r.State.valid() {
		return fmt.Errorf("%w: a state it does not have", ErrMalformed)
	}

	failed := r.State == StateFailed

	switch {
	case failed && !r.Reason.valid():
		return fmt.Errorf("%w: a failure with no reason it has", ErrMalformed)
	case !failed && (r.Reason != "" || r.Step != ""):
		return fmt.Errorf("%w: a reason or a step beside a setup that did not fail", ErrMalformed)
	case r.Step != "" && !stepRule.MatchString(r.Step):
		return fmt.Errorf("%w: a step that names no service and no step of billet's", ErrMalformed)
	case r.Commit != "" && !commitRule.MatchString(r.Commit):
		return fmt.Errorf("%w: a commit that is no whole commit", ErrMalformed)
	case r.Seconds < 0 || r.Seconds > maxSeconds:
		return fmt.Errorf("%w: a time outside 0 to %d seconds", ErrMalformed, maxSeconds)
	}

	return nil
}

// maxLine bounds one record's line: a state, a reason, a step of 63 bytes, a commit and a
// time, about 200 bytes.
const maxLine = 512

// Encode is r's one line, newline-terminated, or an error for a record Check refuses.
func (r Record) Encode() ([]byte, error) {
	if err := r.Check(); err != nil {
		return nil, err
	}

	line, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("guestsetup: encode: %w", err)
	}

	if len(line) > maxLine {
		return nil, fmt.Errorf("%w: %d bytes, more than %d", ErrMalformed, len(line), maxLine)
	}

	return append(line, '\n'), nil
}

// decode reads one record's line strictly: one JSON object naming only a record's members,
// that Check accepts, and whose encoding is the line itself, so nothing a decoder would read
// the same while it says something else is taken.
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

// ReadAnswer reads one record from r: one line of at most maxLine bytes that decode accepts,
// and then the end of the stream, since the service answers once and closes. Anything else
// is ErrMalformed or the stream's own error, could-not-tell either way, and its words quote
// nothing the guest wrote. The caller bounds the time.
func ReadAnswer(r io.Reader) (Record, error) {
	br := bufio.NewReaderSize(r, maxLine+1)

	var line []byte

	for {
		b, err := br.ReadByte()
		if err != nil {
			return Record{}, fmt.Errorf("guestsetup: read the answer: %w", err)
		}

		if b == '\n' {
			break
		}

		if len(line) >= maxLine {
			return Record{}, fmt.Errorf("%w: a line longer than %d bytes", ErrMalformed, maxLine)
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
		return Record{}, fmt.Errorf("guestsetup: read the answer's end: %w", err)
	}

	return rec, nil
}

// WriteStatus records r at path, whole or not at all, through billet's one durable install:
// written beside it and renamed into place, readable by everyone in the guest, as its
// stack's status is.
func WriteStatus(path string, r Record) error {
	line, err := r.Encode()
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := (durablefile.Installer{}).MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("guestsetup: make %s: %w", dir, err)
	}

	_, err = durablefile.Installer{}.Install(dir, filepath.Base(path), 0o644, func(w io.Writer) error {
		_, err := w.Write(line)

		return err
	})
	if err != nil {
		return fmt.Errorf("guestsetup: write the record: %w", err)
	}

	return nil
}

// ReadStatus reads the record at path for the service's answer, through billet's one open
// of a regular file (no link followed, no FIFO waited on), of at most one line that decode
// accepts. An absent record is StateNotAsked's to say only to its caller: ErrNoRecord. A
// record that is not a regular file is neither absent nor malformed: could-not-tell.
func ReadStatus(path string) (Record, error) {
	raw, err := regularfile.ReadFile(path, maxLine+1, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Record{}, ErrNoRecord
	case errors.Is(err, regularfile.ErrTooLarge):
		return Record{}, fmt.Errorf("%w: the record is past its bound", ErrMalformed)
	case err != nil:
		return Record{}, fmt.Errorf("guestsetup: read the record: %w", err)
	}

	line, ok := bytes.CutSuffix(raw, []byte("\n"))
	if !ok || bytes.IndexByte(line, '\n') >= 0 {
		return Record{}, fmt.Errorf("%w: the record is not one line", ErrMalformed)
	}

	return decode(line)
}

// ErrNoRecord is a guest that recorded no setup: one never asked to run one.
var ErrNoRecord = errors.New("guestsetup: no setup is recorded")
