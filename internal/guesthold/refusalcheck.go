package guesthold

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// Refusal asks a fork whose barrier refused it which check refused it (#2065), and is answered
// "refusal" and, where the barrier said, the step it was in (StepNames), the check (RefusalChecks)
// and, where one was involved, a unit's name (unitWord): the guest's word, which decides
// nothing, since the refusal itself is final either way. A fork that did not refuse, or one whose
// barrier said nothing, answers "refusal" alone. Asked only of a guest whose revision, asked first,
// names RefusalRevision or later; an older guest would not answer it.
const Refusal = "refusal"

// RefusalRevision is the first revision whose hold answers Refusal (#2065).
const RefusalRevision = 18

// RefusalChecks are the checks a fork's barrier refuses it at, a closed set, so the node names one
// without quoting the guest. Each is the barrier's own word for the check that refused.
var RefusalChecks = []string{
	// reseed and judge.
	"reseed", "warm-stack-unread", "units-unlisted", "unknown-unit", "no-systemd", "warm-service-down",
	"warm-stack-labels", "device-key",
	// identity.
	"identity",
	// restart: the clock it reads, then each unit's kill, restart and proof, the run's reads and
	// order, systemd's re-exec, what came and the jobs it waits on, and the warm stack.
	"uptime", "reexec", "order", "cgroup", "kill", "restart", "inactive", "end", "came", "came-unendable",
	"jobs", "warm", "own-files",
	// sweep.
	"clock", "golden-process", "newcomer", "inactive-after-sweep",
	// reprove and finish.
	"identity-changed", "device-key-made", "socket-listened", "warm-final", "bound", "marker", "socket-reopen",
	// after the barrier passed: the receiver of the workspace's secrets that did not start.
	"secrets-receiver",
}

// unitSuffixes are the unit types a barrier names a unit of: what a guest's cgroup holds.
var unitSuffixes = []string{".service", ".scope", ".mount", ".socket", ".swap"}

// unitWord reports whether word is a unit's name a refusal may carry: in partName's grammar, and
// ending as a unit of one of unitSuffixes does, never a bare word.
func unitWord(word string) bool {
	if !partName.MatchString(word) {
		return false
	}

	for _, suffix := range unitSuffixes {
		if len(word) > len(suffix) && strings.HasSuffix(word, suffix) {
			return true
		}
	}

	return false
}

// IsUnitName reports whether word is a unit's name a refusal may carry (unitWord): what a
// golden build's hold may name of what its barrier refused, as a fork's refusal does.
func IsUnitName(word string) bool { return unitWord(word) }

// RefusalCheck is where a fork's barrier refused it, as its guest said: a step of StepNames, a check
// of RefusalChecks, and a unit's name, or none. The guest's word, which decides nothing.
type RefusalCheck struct {
	Step, Check, Unit string
}

// ErrRefusalUnanswered is a guest whose hold ended the connection before answering Refusal.
var ErrRefusalUnanswered = errors.New("guesthold: the guest did not say which check refused it")

// encodeRefusal is a fork's answer to Refusal: where its barrier refused it, once it ran and refused,
// with a unit only where its name is one partName admits; "refusal" alone otherwise, and for a step
// or a check outside the closed sets.
func encodeRefusal(fork *Fork) string {
	if fork.Why == nil || !fork.refused() {
		return Refusal
	}

	w := fork.Why()
	if !slices.Contains(StepNames, w.Step) || !slices.Contains(RefusalChecks, w.Check) {
		return Refusal
	}

	answer := Refusal + " " + w.Step + " " + w.Check
	if unitWord(w.Unit) {
		answer += " " + w.Unit
	}

	return answer
}

// AskRefusal reads a refused fork's "held" from stream and asks which check of its barrier refused
// it (#2065), the guest's own word, which decides nothing. A guest that ends the connection before a
// byte of its answer is ErrRefusalUnanswered; one that answers anything but a step, a check and a
// unit it may name is ErrNotHeld, its answer never quoted. A zero RefusalCheck is a fork that said
// nothing of where. The guest stays held whatever it answers.
func AskRefusal(stream io.ReadWriter) (RefusalCheck, error) {
	r := bufio.NewReader(stream)

	first, err := ReadLine(r)
	if err != nil {
		return RefusalCheck{}, fmt.Errorf("guesthold: read %q: %w", Held, err)
	}

	if first != Held {
		return RefusalCheck{}, fmt.Errorf("%w: expected %q", ErrNotHeld, Held)
	}

	if _, err := io.WriteString(stream, Refusal+"\n"); err != nil {
		return RefusalCheck{}, fmt.Errorf("guesthold: write %q: %w", Refusal, err)
	}

	answer, err := ReadLine(r)

	switch {
	case errors.Is(err, io.EOF):
		return RefusalCheck{}, ErrRefusalUnanswered
	case err != nil:
		return RefusalCheck{}, fmt.Errorf("guesthold: read the refusal: %w", err)
	}

	return parseRefusal(answer)
}

// parseRefusal reads a Refusal answer strictly: its word alone, or with a step of StepNames, a check
// of RefusalChecks and at most a unit's name partName admits.
func parseRefusal(answer string) (RefusalCheck, error) {
	fields := strings.Split(answer, " ")

	switch {
	case fields[0] != Refusal:
		return RefusalCheck{}, fmt.Errorf("%w: the refusal is not one", ErrNotHeld)
	case len(fields) == 1:
		return RefusalCheck{}, nil
	case len(fields) != 3 && len(fields) != 4, !slices.Contains(StepNames, fields[1]),
		!slices.Contains(RefusalChecks, fields[2]), len(fields) == 4 && !unitWord(fields[3]):
		return RefusalCheck{}, fmt.Errorf("%w: the refusal names nothing the barrier says", ErrNotHeld)
	}

	w := RefusalCheck{Step: fields[1], Check: fields[2]}
	if len(fields) == 4 {
		w.Unit = fields[3]
	}

	return w, nil
}
