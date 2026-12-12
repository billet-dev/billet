package guesthold

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Parts asks a fork that proved itself how long each part of its barrier's slow steps took (#1986):
// identity's parts and restart's units, each on the guest's own monotonic clock. It is answered "parts"
// and a count, then that many lines, each a step of StepNames, "/", a part's name and "=" the
// milliseconds it took: the guest's word, which decides nothing. A fork not yet proved, or one whose
// hold times no part, answers "parts 0". Asked only of a fork whose proof names PartsRevision or later;
// an older guest would not answer it.
const Parts = "parts"

// MaxParts bounds how many parts one answer names; a barrier that timed more answers its first.
const MaxParts = 64

// partName is the grammar of a part's name: a systemd unit's, or a word of billet's, never anything
// a line could carry past it.
var partName = regexp.MustCompile(`^[A-Za-z0-9@_.:-]{1,64}$`)

// PartTime is how long one part of a step of a fork's barrier took, as its guest timed it.
type PartTime struct {
	Step, Name string
	Took       time.Duration
}

// ErrPartsUnanswered is a guest whose hold ended the connection before answering Parts.
var ErrPartsUnanswered = errors.New("guesthold: the guest did not say how long its barrier's parts took")

// encodeParts is a fork's answer to Parts: each part its barrier timed that it may name, in the order
// timed, at most MaxParts, once it proved itself; "parts 0" otherwise.
func encodeParts(fork *Fork) []string {
	if fork.Parts == nil || !fork.proven() {
		return []string{Parts + " 0"}
	}

	var lines []string

	for _, p := range fork.Parts() {
		if len(lines) == MaxParts {
			break
		}

		if !slices.Contains(StepNames, p.Step) || !partName.MatchString(p.Name) {
			continue
		}

		lines = append(lines, p.Step+"/"+p.Name+"="+strconv.FormatInt(min(max(p.Took.Milliseconds(), 0), maxStepMillis), 10))
	}

	return append([]string{Parts + " " + strconv.Itoa(len(lines))}, lines...)
}

// AskParts reads a proved fork's "held" from stream and asks how long each part of its barrier's slow
// steps took (#1986), the guest's own word, which decides nothing. A guest that ends the connection
// before a byte of its answer is ErrPartsUnanswered; one that answers anything but parts it may name,
// within bounds, is ErrNotHeld, its answer never quoted. The guest stays held whatever it answers.
func AskParts(stream io.ReadWriter) ([]PartTime, error) {
	r := bufio.NewReader(stream)

	first, err := ReadLine(r)
	if err != nil {
		return nil, fmt.Errorf("guesthold: read %q: %w", Held, err)
	}

	if err := refusalIn(first); err != nil {
		return nil, err
	}

	if first != Held {
		return nil, fmt.Errorf("%w: expected %q", ErrNotHeld, Held)
	}

	if _, err := io.WriteString(stream, Parts+"\n"); err != nil {
		return nil, fmt.Errorf("guesthold: write %q: %w", Parts, err)
	}

	head, err := ReadLine(r)

	switch {
	case errors.Is(err, io.EOF):
		return nil, ErrPartsUnanswered
	case err != nil:
		return nil, fmt.Errorf("guesthold: read the parts: %w", err)
	}

	count, ok := strings.CutPrefix(head, Parts+" ")

	n, err := strconv.Atoi(count)
	if !ok || err != nil || n < 0 || n > MaxParts || strconv.Itoa(n) != count {
		return nil, fmt.Errorf("%w: the parts are not some", ErrNotHeld)
	}

	out := make([]PartTime, 0, n)

	for range n {
		line, err := ReadLine(r)
		if err != nil {
			return nil, fmt.Errorf("%w: the parts ended short", ErrNotHeld)
		}

		p, ok := parsePart(line)
		if !ok {
			return nil, fmt.Errorf("%w: the parts are not some", ErrNotHeld)
		}

		out = append(out, p)
	}

	return out, nil
}

// parsePart reads one part's line strictly: a step of StepNames, "/", a part's name, "=" and a whole
// number of milliseconds within maxStepMillis.
func parsePart(line string) (PartTime, bool) {
	where, ms, ok := strings.Cut(line, "=")
	if !ok {
		return PartTime{}, false
	}

	step, name, ok := strings.Cut(where, "/")
	if !ok || !slices.Contains(StepNames, step) || !partName.MatchString(name) {
		return PartTime{}, false
	}

	n, err := strconv.Atoi(ms)
	if err != nil || n < 0 || n > maxStepMillis || strconv.Itoa(n) != ms {
		return PartTime{}, false
	}

	return PartTime{Step: step, Name: name, Took: time.Duration(n) * time.Millisecond}, true
}
