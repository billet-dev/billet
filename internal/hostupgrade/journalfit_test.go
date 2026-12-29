package hostupgrade

import (
	"bytes"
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
		"lines":          strings.Repeat("a made-up line\tof output\r\n", n/26),
		"zero bytes":     strings.Repeat("\x00", n),
		"control":        strings.Repeat("\x1b[1m\x07", n/5),
		"broken utf-8":   strings.Repeat("\xff", n),
		"cut utf-8":      strings.Repeat("\xe2\x82", n/2),
		"quotes":         strings.Repeat(`"\`, n/2),
		"markup":         strings.Repeat("<&>", n/3),
		"line separator": strings.Repeat("\u2028\u2029", n/6),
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

			whole := "check: refused: " + output + " the last word"
			if err := j.Fail(errors.New(whole)); err != nil {
				t.Fatal(err)
			}
			if j.Failure != whole {
				t.Error("writing the journal shortened the failure its caller holds")
			}

			got := readBack(t, j).Failure
			if !strings.HasPrefix(got, "check: refused: ") || !strings.HasSuffix(got, " the last word") {
				t.Errorf("the failure lost its beginning or its end: %.40q ... %q", got, got[max(0, len(got)-40):])
			}
			if !strings.Contains(got, "bytes of this failure are left out of the journal") {
				t.Error("nothing says the failure was shortened")
			}

			if name == "wide" && strings.ContainsRune(got, '\uFFFD') {
				t.Error("a character was cut in half")
			}

			// AS JSON WRITES IT, within its bound and using most of it.
			var onDisk map[string]json.RawMessage
			body, err := os.ReadFile(filepath.Join(j.Dir, JournalName))
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(body, &onDisk); err != nil {
				t.Fatal(err)
			}
			if n := len(onDisk["failure"]) - 2; n > maxFailureBytes || n < maxFailureBytes*9/10 {
				t.Errorf("the failure takes %d bytes of the %d it may", n, maxFailureBytes)
			}
		})
	}
}

// The bound is of the bytes JSON writes and the count of the bytes that are gone: a zero
// byte is six of the one and one of the other. A failure that fits is kept as it is.
func TestABoundedFailureSaysHowMuchIsLeftOut(t *testing.T) {
	for name, one := range map[string]struct {
		unit  string
		bytes int
	}{
		"plain":      {"a", 1},
		"zero bytes": {"\x00", 6},
	} {
		t.Run(name, func(t *testing.T) {
			most := maxFailureBytes / one.bytes
			fits := strings.Repeat(one.unit, most)
			if got := boundedFailure(fits); got != fits {
				t.Errorf("a failure that fits was changed to %d bytes", len(got))
			}

			head, tail := failureHead/one.bytes, failureTail/one.bytes
			want := strings.Repeat(one.unit, head) +
				fmt.Sprintf("\n[%d bytes of this failure are left out of the journal]\n", most+1-head-tail) +
				strings.Repeat(one.unit, tail)
			if got := boundedFailure(fits + one.unit); got != want {
				t.Errorf("a failure one byte too long was kept as %d bytes, want %d", len(got), len(want))
			}
		})
	}
}

// THE LAST SIZE A READER ACCEPTS IS THE LAST ONE WRITTEN: one byte more is refused,
// with no failure and with one the fixed sentence stands for.
func TestTheLargestJournalWrittenIsTheLargestRead(t *testing.T) {
	for name, failure := range map[string]string{
		"no failure":       "",
		"failure left out": strings.Repeat("a", 1<<20),
	} {
		t.Run(name, func(t *testing.T) {
			j := newJournal(t)
			j.Failure = failure

			// NO ROOM FOR THE TEXT ITSELF, so the padding is counted beside what is kept.
			j.FromVersion = strings.Repeat("v", maxJournalBytes-maxFailureBytes/2)
			body, err := j.render()
			if err != nil {
				t.Fatal(err)
			}
			j.FromVersion += strings.Repeat("v", maxJournalBytes-len(body))

			body, err = j.render()
			if err != nil || len(body) != maxJournalBytes {
				t.Fatalf("a journal of exactly the bound came to %d bytes: %v", len(body), err)
			}
			if err := os.WriteFile(filepath.Join(j.Dir, JournalName), body, 0o600); err != nil {
				t.Fatal(err)
			}
			if got := readBack(t, j).Failure; (got == failureLeftOut) != (failure != "") {
				t.Fatalf("the journal's failure is %.60q, so this case stages the other", got)
			}

			j.FromVersion += "v"
			if body, err := j.render(); err == nil {
				t.Errorf("a journal of %d bytes was not refused", len(body))
			}
		})
	}
}

// ONE FAILURE AFTER ANOTHER, each quoting the one the journal kept, adds nothing up:
// only the first is too long by itself.
func TestFailuresOneAfterAnotherStayReadable(t *testing.T) {
	j := newJournal(t)

	j.Failure = strings.Repeat("\x00", 100_000)

	for i := range 40 {
		cause := fmt.Errorf("attempt %d: %s after %s", i, strings.Repeat("\x00", 300), j.Failure)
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

	if got := readBack(t, j).Failure; got == "" || got != failureLeftOut {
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
			if left := read.Failure == failureLeftOut; left != (name == "left out") {
				t.Fatalf("this case keeps %d bytes of the failure, so it stages the other", len(read.Failure))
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

	if err := Run(t.Context(), Request{Journal: j, Host: host, Log: quiet()}); !errors.Is(err, ErrUnrecorded) ||
		!strings.Contains(err.Error(), "that can be read back") {
		t.Fatalf("the upgrade ended with %.80v, want ErrUnrecorded for the journal's size", err)
	}

	if slices.Contains(host.did, "stop-node") || slices.Contains(host.did, "stop-server") {
		t.Errorf("the upgrade went on past a journal it could not write: %v", host.did)
	}

	after, err := os.ReadFile(filepath.Join(j.Dir, JournalName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Error("the refused journal replaced the one before it")
	}
}
