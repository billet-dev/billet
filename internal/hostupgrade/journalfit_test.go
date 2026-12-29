package hostupgrade

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// longOutputs is output a failed release could print, each a megabyte or more and each
// growing differently as JSON.
func longOutputs() map[string]string {
	const n = 1 << 20

	return map[string]string{
		"plain":          strings.Repeat("a", n),
		"lines":          strings.Repeat("a made-up line of output\n", n/25),
		"zero bytes":     strings.Repeat("\x00", n),
		"control":        strings.Repeat("\x1b[1m\x07", n/5),
		"broken utf-8":   strings.Repeat("\xff", n),
		"cut utf-8":      strings.Repeat("\xe2\x82", n/2),
		"quotes":         strings.Repeat(`"\`, n/2),
		"markup":         strings.Repeat("<&>", n/3),
		"line separator": strings.Repeat("\u2028", n/3),
		"wide":           strings.Repeat("é€😀", n/9),
	}
}

func readBack(t *testing.T, j *Journal) *Journal {
	t.Helper()

	info, err := os.Stat(filepath.Join(j.Dir, JournalName))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > maxJournalBytes {
		t.Fatalf("the journal is %d bytes, past the %d a reader accepts", info.Size(), maxJournalBytes)
	}

	read, err := ReadJournal(j.Dir)
	if err != nil {
		t.Fatalf("a journal billet wrote could not be read back: %v", err)
	}

	return read
}

// WHAT BILLET WRITES, BILLET READS, whatever a failed release printed, with how the
// failure began and how it ended kept.
func TestAJournalIsReadBackWhateverTheFailurePrinted(t *testing.T) {
	for name, output := range longOutputs() {
		t.Run(name, func(t *testing.T) {
			j := newJournal(t)

			if err := j.Fail(errors.New("check: refused: " + output + " the last word")); err != nil {
				t.Fatal(err)
			}

			got := readBack(t, j).Failure
			if !strings.HasPrefix(got, "check: refused: ") || !strings.HasSuffix(got, " the last word") {
				t.Errorf("the failure lost its beginning or its end: %.40q ... %q", got, got[max(0, len(got)-40):])
			}
			if !strings.Contains(got, "bytes of this failure are left out of the journal") {
				t.Error("nothing says the failure was shortened")
			}

			// AS JSON WRITES IT, within its bound and using most of it.
			encoded, err := json.Marshal(boundedFailure(j.Failure))
			if err != nil {
				t.Fatal(err)
			}
			if n := len(encoded) - 2; n > maxFailureBytes || n < maxFailureBytes*9/10 {
				t.Errorf("the failure takes %d bytes of the %d it may", n, maxFailureBytes)
			}
		})
	}
}

// The count is of the bytes that are gone, and a failure that fits is kept as it is.
func TestABoundedFailureSaysHowMuchIsLeftOut(t *testing.T) {
	fits := strings.Repeat("a", maxFailureBytes)
	if got := boundedFailure(fits); got != fits {
		t.Errorf("a failure that fits was changed to %d bytes", len(got))
	}

	want := strings.Repeat("a", failureHead) + fmt.Sprintf("\n[%d bytes of this failure are left out of the journal]\n",
		maxFailureBytes+1-failureHead-failureTail) + strings.Repeat("a", failureTail)
	if got := boundedFailure(fits + "a"); got != want {
		t.Errorf("a failure one byte too long was kept as %d bytes, want %d", len(got), len(want))
	}
}

// ONE FAILURE AFTER ANOTHER, each quoting the one the journal kept, adds nothing up.
func TestFailuresOneAfterAnotherStayReadable(t *testing.T) {
	j := newJournal(t)

	for i := range 5 {
		cause := fmt.Errorf("attempt %d: %s after %s", i, strings.Repeat("\x00", 100_000), j.Failure)
		if err := j.Fail(cause); err != nil {
			t.Fatal(err)
		}

		j = readBack(t, j)
		if !strings.HasPrefix(j.Failure, fmt.Sprintf("attempt %d: ", i)) {
			t.Fatalf("attempt %d is not the failure on the disk: %.40q", i, j.Failure)
		}
	}
}

// A FAILURE THERE IS NO ROOM FOR IS ONE FIXED SENTENCE, NEVER NOTHING.
func TestAFailureWithNoRoomIsNeverEmpty(t *testing.T) {
	j := newJournal(t)
	j.FromVersion = strings.Repeat("v", maxJournalBytes-(8<<10))

	if err := j.Fail(errors.New(strings.Repeat("a", 1<<20))); err != nil {
		t.Fatal(err)
	}

	if got := readBack(t, j).Failure; got != failureLeftOut {
		t.Errorf("the journal's failure is %.60q, want the sentence that stands for it", got)
	}
}

// A RESUME ROLLS BACK, NEVER ON, from a journal whose failure was shortened and from one
// whose failure was left out, read from the disk as a new process reads it.
func TestAResumeRollsBackFromAShortenedFailure(t *testing.T) {
	for name, from := range map[string]string{
		"shortened": "v0.3.26",
		"left out":  strings.Repeat("v", maxJournalBytes-(8<<10)),
	} {
		t.Run(name, func(t *testing.T) {
			j := newJournal(t)
			j.FromVersion = from
			failed := &fakeHost{failAt: "probe", failWith: fmt.Errorf("%w: %s", ErrUnsafeToRestore,
				strings.Repeat("\x00", 1<<20))}

			if err := Run(t.Context(), Request{Journal: j, Host: failed, Log: quiet()}); !errors.Is(err, ErrCordoned) ||
				errors.Is(err, ErrUnrecorded) {
				t.Fatalf("the failed upgrade ended with %.80v, want a recorded cordon", err)
			}

			read := readBack(t, j)
			if name == "left out" && read.Failure != failureLeftOut {
				t.Fatalf("this case keeps %d bytes of the failure, so it stages nothing", len(read.Failure))
			}
			read.Resumed = true

			host := &fakeHost{}
			if err := Run(t.Context(), Request{Journal: read, Host: host, Log: quiet()}); !errors.Is(err, ErrRolledBack) {
				t.Fatalf("the resume ended with %.80v, want a rollback", err)
			}
			if !slices.Contains(host.did, "restore-ledger") || slices.Contains(host.did, "probe") {
				t.Errorf("the resume did %v, want the ledger restored and nothing probed", host.did)
			}
			if got := readBack(t, read).Step; got != StepRolledBack {
				t.Errorf("the journal says %s after the resume", got)
			}
		})
	}
}

// A JOURNAL TOO LARGE FOR ANOTHER REASON IS REFUSED AS A FULL DISK REFUSES IT: the one
// before it stays readable, and the upgrade stops there with nothing stopped.
func TestAJournalThatCannotBeMadeToFitStopsTheUpgrade(t *testing.T) {
	j := newJournal(t)
	before, err := os.ReadFile(filepath.Join(j.Dir, JournalName))
	if err != nil {
		t.Fatal(err)
	}

	j.FromVersion = strings.Repeat("v", maxJournalBytes)
	host := &fakeHost{}

	if err := Run(t.Context(), Request{Journal: j, Host: host, Log: quiet()}); !errors.Is(err, ErrUnrecorded) {
		t.Fatalf("the upgrade ended with %.80v, want ErrUnrecorded", err)
	}

	if slices.Contains(host.did, "stop-node") || slices.Contains(host.did, "stop-server") {
		t.Errorf("the upgrade went on past a journal it could not write: %v", host.did)
	}

	after, err := os.ReadFile(filepath.Join(j.Dir, JournalName))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Error("the refused journal replaced the one before it")
	}
}
