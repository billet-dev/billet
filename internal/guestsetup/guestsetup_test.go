package guestsetup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const aCommit = "0123456789abcdef0123456789abcdef01234567"

// EVERY STATE AND REASON BILLET WRITES READS BACK AS ITSELF, through the encoding the
// service answers with.
func TestARecordReadsBackAsWritten(t *testing.T) {
	t.Parallel()

	for _, rec := range []Record{
		{State: StateNotAsked},
		{State: StateNoneDeclared, Commit: aCommit},
		{State: StateRunning, Commit: aCommit, Seconds: 3},
		{State: StateRan, Commit: aCommit, Seconds: 41.5},
		{State: StateFailed, Reason: ReasonDeclarationRefused, Commit: aCommit},
		{State: StateFailed, Reason: ReasonCheckoutUnread},
		{State: StateFailed, Reason: ReasonStackFailed, Commit: aCommit},
		{State: StateFailed, Reason: ReasonStackUnhealthy, Step: "postgres", Commit: aCommit},
		{State: StateFailed, Reason: ReasonWarmUpFailed, Step: "warm_up", Commit: aCommit},
		{State: StateFailed, Reason: ReasonStartFailed, Step: "start", Commit: aCommit},
		{State: StateFailed, Reason: ReasonTimedOut, Step: "warm_up", Commit: aCommit},
		{State: StateFailed, Reason: ReasonNotStarted},
		{State: StateFailed, Reason: ReasonStopped, Step: "warm_up", Commit: aCommit},
		{State: StateRan, Commit: strings.Repeat("e", 64), Seconds: 2},
	} {
		line, err := rec.Encode()
		if err != nil {
			t.Fatalf("%+v does not encode: %v", rec, err)
		}

		got, err := ReadAnswer(bytes.NewReader(line))
		if err != nil {
			t.Fatalf("%s does not read back: %v", line, err)
		}

		if got != rec {
			t.Fatalf("read %+v, wrote %+v", got, rec)
		}
	}
}

// WHAT NO GUEST OF BILLET'S WRITES IS REFUSED, AS ErrMalformed, AND QUOTED NOWHERE: a state or
// a reason outside the sets, a reason or a step beside a setup that did not fail, a step or a
// commit outside their grammar, a member the record does not name, a second value, a line
// past its bound, anything after the line, and a spelling that is not the record's own.
func TestWhatNoGuestWritesIsRefused(t *testing.T) {
	t.Parallel()

	for name, line := range map[string]string{
		"an unknown state":           `{"state":"done"}`,
		"a failure with no reason":   `{"state":"failed"}`,
		"an unknown reason":          `{"state":"failed","reason":"exploded"}`,
		"a reason beside a success":  `{"state":"ran","reason":"timed_out"}`,
		"a step beside a success":    `{"state":"ran","step":"warm_up"}`,
		"a step out of grammar":      `{"state":"failed","reason":"stack_unhealthy","step":"Post Gres"}`,
		"a commit cut short":         `{"state":"ran","commit":"0123"}`,
		"a commit of neither length": `{"state":"ran","commit":"` + strings.Repeat("e", 52) + `"}`,
		"a negative time":            `{"state":"ran","seconds":-1}`,
		"an unknown member":          `{"state":"ran","note":"hello"}`,
		"two values":                 `{"state":"ran"}{"state":"ran"}`,
		"a member twice":             `{"state":"failed","state":"ran"}`,
		"another spelling":           `{ "state":"ran"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := ReadAnswer(strings.NewReader(line + "\n"))
			if !errors.Is(err, ErrMalformed) {
				t.Fatalf("read %v, want ErrMalformed", err)
			}

			if strings.Contains(err.Error(), "hello") || strings.Contains(err.Error(), "exploded") {
				t.Fatalf("the refusal quotes the guest: %v", err)
			}
		})
	}

	if _, err := ReadAnswer(strings.NewReader(`{"state":"ran"}` + "\nmore")); !errors.Is(err, ErrMalformed) {
		t.Fatalf("an answer followed by more read as %v", err)
	}

	if _, err := ReadAnswer(strings.NewReader(`{"state":"ran"}`)); err == nil {
		t.Fatal("an answer with no end of line was read")
	}

	// A LINE PAST ITS BOUND IS REFUSED AT THE BOUND, never read to its end: here it has none.
	if _, err := ReadAnswer(strings.NewReader(strings.Repeat(" ", 4096))); !errors.Is(err, ErrMalformed) {
		t.Fatalf("a line past its bound read as %v, want ErrMalformed", err)
	}
}

// THE GUEST'S RECORD IS WRITTEN WHOLE AND READ BACK; one never written is ErrNoRecord, and a
// link where the record is, or a file that is not one line, is never read.
func TestTheGuestsRecordIsWrittenAndRead(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "billet", "setup.json")

	if _, err := ReadStatus(path); !errors.Is(err, ErrNoRecord) {
		t.Fatalf("an absent record reads as %v, want ErrNoRecord", err)
	}

	want := Record{State: StateFailed, Reason: ReasonWarmUpFailed, Step: "warm_up", Commit: aCommit, Seconds: 2}
	if err := WriteStatus(path, want); err != nil {
		t.Fatalf("WriteStatus: %v", err)
	}

	got, err := ReadStatus(path)
	if err != nil || got != want {
		t.Fatalf("read %+v, %v; wrote %+v", got, err, want)
	}

	if err := WriteStatus(path, Record{State: StateRan, Reason: ReasonTimedOut}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("a record Check refuses was written: %v", err)
	}

	if again, err := ReadStatus(path); err != nil || again != want {
		t.Fatalf("a refused write changed the record: %+v, %v", again, err)
	}

	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadStatus(link); err == nil || errors.Is(err, ErrNoRecord) || errors.Is(err, ErrMalformed) {
		t.Fatalf("a link where the record is read as %v, want an open that refused it", err)
	}

	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("the record is %v (%v), want readable by everyone in the guest, 0644", info.Mode(), err)
	}

	two := filepath.Join(dir, "two.json")
	if err := os.WriteFile(two, []byte(`{"state":"ran"}`+"\n"+`{"state":"ran"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadStatus(two); !errors.Is(err, ErrMalformed) {
		t.Fatalf("a record of two lines read as %v", err)
	}
}
