package guest

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/billet-dev/billet/internal/guestgolden"
	"github.com/billet-dev/billet/internal/gueststack"
)

// THE SERVICE'S STACK ANSWER IS THE GUEST'S RECORD, AS GOLDEN START WROTE IT (#518): none written is
// a stack not started, the record golden start writes is answered as written, and one that cannot
// be read (a link where the record is, or a line that is no record) is answered with nothing,
// which its asker reads as could-not-tell, never as not started.
func TestTheServicesStackAnswerIsTheGuestsRecord(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "stack.json")
	answer := stackAnswer(path)

	read := func() (gueststack.Record, bool) {
		line := answer(t.Context())
		if line == nil {
			return gueststack.Record{}, false
		}

		rec, err := gueststack.ReadAnswer(bytes.NewReader(line))
		if err != nil {
			t.Fatalf("the service answered %q, which does not read: %v", line, err)
		}

		return rec, true
	}

	if rec, ok := read(); !ok || rec.State != gueststack.StateNotStarted {
		t.Fatalf("with no record the service answered %+v (%t), want not started", rec, ok)
	}

	// WHAT GOLDEN START WRITES, through its own writer, is what the service answers.
	written := guestgolden.StackStatus{State: guestgolden.StackFailed, Seconds: 1, Began: "2026-12-13T20:08:40Z",
		Services: map[string]string{"api": guestgolden.StackStarting},
		Start: &guestgolden.StartOutcome{Result: "exit-code", Exit: "status 1",
			Output: guestgolden.BoundOutput([]string{"stack: ERROR: no api/.env"})}}
	if err := guestgolden.WriteStatus(path, written); err != nil {
		t.Fatal(err)
	}

	if rec, ok := read(); !ok || rec.State != guestgolden.StackFailed || rec.Start == nil ||
		rec.Start.Output[0] != "stack: ERROR: no api/.env" {
		t.Fatalf("with golden start's record the service answered %+v (%t)", rec, ok)
	}

	if err := os.WriteFile(path, []byte("not a record\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if line := answer(context.Background()); line != nil {
		t.Fatalf("a record that does not read was answered %q, want nothing", line)
	}

	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(filepath.Join(dir, "elsewhere.json"), link); err != nil {
		t.Fatal(err)
	}

	if line := stackAnswer(link)(t.Context()); line != nil {
		t.Fatalf("a link where the record is was answered %q, want nothing", line)
	}
}
