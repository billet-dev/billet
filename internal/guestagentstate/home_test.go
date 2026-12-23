package guestagentstate

import (
	"bytes"
	"context"
	"testing"
)

// THE HOME'S REQUEST IS ANSWERED BY ITS OWN READER, NEVER ANOTHER'S (#1158); a service with none,
// or whose reader answers nothing, answers nothing, which its asker reads as could-not-tell.
func TestTheServiceAnswersTheHomesRequestWithItsOwnReader(t *testing.T) {
	t.Parallel()

	home := []byte(`{"state":"answering"}` + "\n")
	other := func(context.Context) []byte {
		t.Error("another reader was asked")

		return []byte("{}\n")
	}

	got, err := exchange(t, Readers{Setup: other, Stack: other,
		Home: func(context.Context) []byte { return home }}, AskHome)
	if err != nil || !bytes.Equal(got, home) {
		t.Fatalf("the home's request was answered %q (%v), want %q", got, err, home)
	}

	for name, readers := range map[string]Readers{"none": {Setup: other, Stack: other},
		"one that cannot tell": {Home: func(context.Context) []byte { return nil }}} {
		if got, err := exchange(t, readers, AskHome); err == nil || len(got) != 0 {
			t.Errorf("a service with %s answered %q (%v), want nothing", name, got, err)
		}
	}
}
