package guestagentstate

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"
)

// exchange runs one exchange of the service's with readers: the asker writes ask's request
// and reads everything answered.
func exchange(t *testing.T, readers Readers, ask func(io.Writer) error) ([]byte, error) {
	t.Helper()

	asker, service := net.Pipe()
	served := make(chan error, 1)

	go func() {
		defer service.Close()

		served <- ReplyWith(t.Context(), service, readers)
	}()

	if err := asker.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if err := ask(asker); err != nil {
		t.Fatalf("ask = %v", err)
	}

	got, err := io.ReadAll(asker)
	if err != nil {
		t.Fatalf("read the answer: %v", err)
	}

	return got, <-served
}

// THE SERVICE ANSWERS THE SETUP'S REQUEST WITH ITS READER'S LINE (#1588), and the state's
// with the state's: each request its own reader, never the other's. A service with no setup's
// reader, as an older guest's, answers that request with nothing, which its asker reads as
// could-not-tell.
func TestTheServiceAnswersTheSetupsRequestWithItsOwnReader(t *testing.T) {
	t.Parallel()

	line := []byte(`{"state":"ran"}` + "\n")

	readers := Readers{
		State: func(context.Context) Answer {
			t.Error("the setup's request was answered with the agent's state")

			return Answer{}
		},
		Setup: func(context.Context) []byte { return line },
	}

	got, err := exchange(t, readers, AskSetup)
	if err != nil || !bytes.Equal(got, line) {
		t.Fatalf("the setup's request was answered %q (%v), want %q", got, err, line)
	}

	// AND THE STATE'S WITH THE STATE'S, the setup's reader present beside it.
	state := Answer{Session: SessionUp, State: StateWorking}
	want, err := state.encode()
	if err != nil {
		t.Fatal(err)
	}

	got, err = exchange(t, Readers{
		State: func(context.Context) Answer { return state },
		Setup: func(context.Context) []byte {
			t.Error("the state's request was answered with the setup's record")

			return line
		},
	}, Ask)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("the state's request was answered %q (%v), want %q", got, err, want)
	}

	got, err = exchange(t, Readers{State: func(context.Context) Answer { return Answer{Session: SessionUp} }},
		AskSetup)
	if err == nil || len(got) != 0 {
		t.Fatalf("a service with no setup's reader answered %q (%v), want nothing", got, err)
	}

	got, err = exchange(t, Readers{Setup: func(context.Context) []byte { return nil }}, AskSetup)
	if err == nil || len(got) != 0 {
		t.Fatalf("a setup's reader with nothing to say was answered %q (%v), want nothing", got, err)
	}
}
