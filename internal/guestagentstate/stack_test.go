package guestagentstate

import (
	"bytes"
	"context"
	"testing"
)

// THE STACK'S REQUEST IS ANSWERED BY ITS OWN READER, NEVER ANOTHER'S (#518): the stack's record
// for the stack's request, the setup's for the setup's; a service with no stack's reader, or one
// whose reader answers nothing, answers nothing, which its asker reads as could-not-tell.
func TestTheServiceAnswersTheStacksRequestWithItsOwnReader(t *testing.T) {
	t.Parallel()

	stack := []byte(`{"state":"failed","seconds":1}` + "\n")
	setup := []byte(`{"state":"ran"}` + "\n")

	readers := Readers{
		State: func(context.Context) Answer {
			t.Error("the stack's request was answered with the agent's state")

			return Answer{}
		},
		Setup: func(context.Context) []byte {
			t.Error("the stack's request was answered with the setup's record")

			return setup
		},
		Stack: func(context.Context) []byte { return stack },
	}

	if got, err := exchange(t, readers, AskStack); err != nil || !bytes.Equal(got, stack) {
		t.Fatalf("the stack's request was answered %q (%v), want %q", got, err, stack)
	}

	readers.Setup = func(context.Context) []byte { return setup }
	readers.Stack = func(context.Context) []byte {
		t.Error("the setup's request was answered with the stack's record")

		return stack
	}

	if got, err := exchange(t, readers, AskSetup); err != nil || !bytes.Equal(got, setup) {
		t.Fatalf("the setup's request was answered %q (%v), want %q", got, err, setup)
	}

	if got, err := exchange(t, Readers{Setup: func(context.Context) []byte { return setup }}, AskStack); err == nil ||
		len(got) != 0 {
		t.Errorf("a service with no stack's reader answered %q (%v), want nothing", got, err)
	}

	if got, err := exchange(t, Readers{Stack: func(context.Context) []byte { return nil }}, AskStack); err == nil ||
		len(got) != 0 {
		t.Errorf("a stack's reader answering nothing answered %q (%v), want nothing", got, err)
	}
}
