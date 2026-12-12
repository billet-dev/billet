package guesthold

import (
	"bufio"
	"errors"
	"io"
	"net"
	"slices"
	"testing"
	"time"
)

// A PROVED FORK SAYS, AT ITS HOLD, HOW LONG EACH STEP OF ITS BARRIER TOOK (#1910), as the barrier
// timed them, in order; asking leaves it held. Before its proof it says none, so a node asking too
// early learns nothing rather than a barrier's half.
func TestAProvedForkSaysHowLongItsBarriersStepsTook(t *testing.T) {
	t.Parallel()

	fork, _, _ := aFork(anIdentity)
	fork.Steps = func() []StepTime {
		return []StepTime{{Name: "reseed", Took: 12 * time.Millisecond}, {Name: "judge", Took: 1500 * time.Millisecond},
			{Name: "finish", Took: 3 * time.Millisecond}}
	}

	// NOT YET PROVED: no steps.
	node, released := answer(t, fork)

	if steps, err := AskSteps(node); err != nil || len(steps) != 0 {
		t.Fatalf("an unproved fork's steps = %v, %v, want none", steps, err)
	}

	_ = node.Close()

	if <-released {
		t.Fatal("asking the steps released the guest")
	}

	// PROVED, then asked.
	node, _ = answer(t, fork)

	if _, err := ProveUnique(node, time.Now); err != nil {
		t.Fatalf("ProveUnique: %v", err)
	}

	_ = node.Close()

	node, released = answer(t, fork)

	steps, err := AskSteps(node)
	if err != nil {
		t.Fatalf("AskSteps: %v", err)
	}

	want := []StepTime{{Name: "reseed", Took: 12 * time.Millisecond}, {Name: "judge", Took: 1500 * time.Millisecond},
		{Name: "finish", Took: 3 * time.Millisecond}}
	if !slices.Equal(steps, want) {
		t.Fatalf("the steps = %v, want %v", steps, want)
	}

	_ = node.Close()

	if <-released {
		t.Fatal("asking the steps released the guest")
	}
}

// A FORK WHOSE HOLD TIMES NOTHING, AND ONE WHOSE BARRIER NAMES A STEP OUTSIDE THE SET, answers only
// the steps it may name: none, or those of StepNames, each bounded.
func TestAForksAnswerNamesOnlyStepsItMay(t *testing.T) {
	t.Parallel()

	fork, _, _ := aFork(anIdentity)
	fork.Steps = func() []StepTime {
		return []StepTime{{Name: "a step of its own", Took: time.Second}, {Name: "sweep", Took: time.Hour}}
	}

	node, _ := answer(t, fork)
	if _, err := ProveUnique(node, time.Now); err != nil {
		t.Fatalf("ProveUnique: %v", err)
	}

	_ = node.Close()

	node, _ = answer(t, fork)
	t.Cleanup(func() { _ = node.Close() })

	steps, err := AskSteps(node)
	if err != nil {
		t.Fatalf("AskSteps: %v", err)
	}

	if want := []StepTime{{Name: "sweep", Took: maxStepMillis * time.Millisecond}}; !slices.Equal(steps, want) {
		t.Fatalf("the steps = %v, want only sweep, bounded: %v", steps, want)
	}
}

// AN ANSWER IS READ WHOLE OR NOT AT ALL: an older guest's ended connection is ErrStepsUnanswered,
// could-not-tell; anything not steps of the set, in order, once each and in bounds, is ErrNotHeld.
func TestStepsAreReadWholeOrNotAtAll(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		first, answer string
		want          error
	}{
		"an older guest":    {first: Held, want: ErrStepsUnanswered},
		"another word":      {first: Held, answer: "revision 14", want: ErrNotHeld},
		"a step of its own": {first: Held, answer: Steps + " sideways=10", want: ErrNotHeld},
		"out of order":      {first: Held, answer: Steps + " judge=10 reseed=5", want: ErrNotHeld},
		"twice":             {first: Held, answer: Steps + " judge=10 judge=5", want: ErrNotHeld},
		"not a number":      {first: Held, answer: Steps + " judge=ten", want: ErrNotHeld},
		"a negative":        {first: Held, answer: Steps + " judge=-1", want: ErrNotHeld},
		"a leading zero":    {first: Held, answer: Steps + " judge=010", want: ErrNotHeld},
		"past its bound":    {first: Held, answer: Steps + " judge=600001", want: ErrNotHeld},
		"no value":          {first: Held, answer: Steps + " judge", want: ErrNotHeld},
		"two spaces":        {first: Held, answer: Steps + "  judge=1", want: ErrNotHeld},
		"a refusal":         {first: Unfit + " " + RefusedServices, want: ErrUnfit},
		"not held":          {first: Released, want: ErrNotHeld},
	} {
		node, guest := net.Pipe()

		go func() {
			defer guest.Close()

			if _, err := io.WriteString(guest, c.first+"\n"); err != nil {
				return
			}

			if _, err := bufio.NewReader(guest).ReadString('\n'); err != nil || c.answer == "" {
				return
			}

			if _, err := io.WriteString(guest, c.answer+"\n"); err != nil {
				return
			}
		}()

		if steps, err := AskSteps(node); !errors.Is(err, c.want) || steps != nil {
			t.Errorf("%s: AskSteps = %v, %v, want %v", name, steps, err, c.want)
		}

		_ = node.Close()
	}
}

// EVERY STEP AT ITS BOUND FITS ONE LINE, so the longest answer a guest may give is read.
func TestTheLongestStepsAnswerFitsALine(t *testing.T) {
	t.Parallel()

	fork, _, _ := aFork(anIdentity)
	fork.Steps = func() []StepTime {
		var all []StepTime
		for _, n := range StepNames {
			all = append(all, StepTime{Name: n, Took: maxStepMillis * time.Millisecond})
		}

		return all
	}

	fork.passed = true

	if answer := encodeSteps(fork); len(answer) > maxLine {
		t.Fatalf("the longest answer is %d bytes, past a line's %d: %q", len(answer), maxLine, answer)
	}

	steps, err := parseSteps(encodeSteps(fork))
	if err != nil || len(steps) != len(StepNames) {
		t.Fatalf("the longest answer reads %v, %v, want every step", steps, err)
	}
}
