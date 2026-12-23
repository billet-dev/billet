// Package guesthome is what a workspace's guest says of its owner's CephFS home and the
// cluster that holds it (#1158): whether the home answers, since when it has not, and when it
// last came back having dropped what the guest had not written. The guest's kernel says each
// in its log (Watch); its agent-state service answers it to its node
// (guestagentstate.RequestHome), and the control plane reads it through a relay stream.
//
// WHAT THE GUEST SAYS IS ITS GUEST'S WORD, from a closed set, labelled so wherever it is
// shown, and a ground for no decision. An answer the asker cannot read is could-not-tell,
// never a home that answers.
//
// A leaf: the standard library, x/sys/unix and kmsg.
package guesthome

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"
)

// State is how a workspace's home and its cluster are, as its guest says.
type State string

const (
	// StateNone is a guest with no CephFS home mounted, one of another kind included: nothing
	// here is said of it.
	StateNone State = "none"
	// StateAnswering is a home that answers, with nothing to tell its owner.
	StateAnswering State = "answering"
	// StateNotAnswering is a home whose cluster stopped answering, At when the kernel said so,
	// about a minute into the outage: what needs the home waits.
	StateNotAnswering State = "not_answering"
	// StateReconnected is a home that came back At, its last seconds of writes and its file
	// locks dropped, until its agent is started again, it is mounted afresh or Told has passed.
	StateReconnected State = "reconnected"
)

// Told is how long a reconnection is said for.
const Told = 24 * time.Hour

// States is every state a guest may say; an answer saying another is refused.
func States() []State {
	return []State{StateNone, StateAnswering, StateNotAnswering, StateReconnected}
}

// Record is what a guest says of its home.
type Record struct {
	State State `json:"state"`
	// At is when, beside StateNotAnswering and StateReconnected alone, by the guest's clock, in
	// UTC to the second.
	At string `json:"at,omitempty"`
}

// ErrMalformed is an answer that is not one a guest of billet's writes.
var ErrMalformed = errors.New("guesthome: the guest's answer is not a home's record")

// maxLine bounds a record's line: a state and a time.
const maxLine = 128

// Check refuses a record no guest of billet's writes.
func (r Record) Check() error {
	if !slices.Contains(States(), r.State) {
		return fmt.Errorf("%w: a state it does not have", ErrMalformed)
	}

	dated := r.State == StateNotAnswering || r.State == StateReconnected
	if !dated {
		if r.At != "" {
			return fmt.Errorf("%w: a time beside a state that has none", ErrMalformed)
		}

		return nil
	}

	t, err := time.Parse(time.RFC3339, r.At)
	if err != nil || t.UTC().Format(time.RFC3339) != r.At {
		return fmt.Errorf("%w: a time that is not RFC 3339 in UTC to the second", ErrMalformed)
	}

	return nil
}

// Encode is r's one line, newline-terminated, or an error for a record Check refuses.
func (r Record) Encode() ([]byte, error) {
	if err := r.Check(); err != nil {
		return nil, err
	}

	line, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("guesthome: encode: %w", err)
	}

	return append(line, '\n'), nil
}

// ReadAnswer reads one record from r: one line that is a record's own encoding, and then the
// end of the stream. Anything else is ErrMalformed or the stream's own error, could-not-tell
// either way, and its words quote nothing the guest wrote. The caller bounds the time.
func ReadAnswer(r io.Reader) (Record, error) {
	br := bufio.NewReader(io.LimitReader(r, maxLine+2))

	line, err := br.ReadBytes('\n')

	switch {
	case errors.Is(err, io.EOF) && len(line) > maxLine:
		return Record{}, fmt.Errorf("%w: a line longer than %d bytes", ErrMalformed, maxLine)
	case err != nil:
		return Record{}, fmt.Errorf("guesthome: read the answer: %w", err)
	}

	var rec Record
	if err := json.Unmarshal(line, &rec); err != nil {
		return Record{}, fmt.Errorf("%w: it is not one JSON record", ErrMalformed)
	}

	own, err := rec.Encode()
	if err != nil {
		return Record{}, err
	}

	if !bytes.Equal(own, line) {
		return Record{}, fmt.Errorf("%w: it is not a record's own encoding", ErrMalformed)
	}

	switch _, err := br.ReadByte(); {
	case err == nil:
		return Record{}, fmt.Errorf("%w: it is followed by more", ErrMalformed)
	case !errors.Is(err, io.EOF):
		return Record{}, fmt.Errorf("guesthome: read the answer's end: %w", err)
	}

	return rec, nil
}
