//go:build linux

package kmsg

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A READ RETURNS ONLY THE KERNEL'S RECORDS, counts every record's place, and says it lost
// one it overran or could not parse: a reseed's words a process logged are never returned,
// and a read that skipped a record never reads whole.
func TestAReadReturnsTheKernelsOwnAndSaysWhatItLost(t *testing.T) {
	t.Parallel()

	replay := func(answers ...any) func([]byte) (int, error) {
		i := 0

		return func(buf []byte) (int, error) {
			if i == len(answers) {
				return 0, unix.EAGAIN
			}

			a := answers[i]
			i++

			if err, ok := a.(error); ok {
				return 0, err
			}

			s, ok := a.(string)
			if !ok {
				t.Fatalf("a replayed answer is neither a record nor an error: %T", a)
			}

			return copy(buf, s), nil
		}
	}

	at := func() time.Time { return time.Unix(0, 0) }

	log, err := readLog(replay("6,0,0,-;Linux version\n", "14,1,5,-;"+ForkReseed+"\n", "6,2,9,-;"+ForkReseed+"\n"),
		time.Second, at)
	if err != nil || !log.Read || log.Lost || log.First != 0 || log.Last != 2 || len(log.Records) != 2 ||
		log.Records[1] != (Record{Seq: 2, Micros: 9, Message: ForkReseed}) {
		t.Errorf("a read with a process's reseed among the kernel's = %+v, %v", log, err)
	}

	for name, answers := range map[string][]any{
		"overrun":     {"6,0,0,-;a\n", unix.EPIPE, "6,5,9,-;b\n"},
		"unparseable": {"6,0,0,-;a\n", "6,1,t,-;b\n", "6,2,9,-;c\n"},
	} {
		if log, err := readLog(replay(answers...), time.Second, at); err != nil || !log.Lost || log.Holds(0) {
			t.Errorf("%s: %+v, %v; want a read that lost a record", name, log, err)
		}
	}

	// AN OVERRUN BEFORE THE FIRST RECORD is where the log now begins, which loses nothing.
	if log, err := readLog(replay(unix.EPIPE, "6,7,9,-;a\n"), time.Second, at); err != nil || log.Lost || log.First != 7 {
		t.Errorf("an overrun before the first record: %+v, %v", log, err)
	}
}

// A PROCESS'S LINE IN THE KERNEL'S LOG IS NEVER THE KERNEL'S, on a real kernel: root
// writes one that reads as a device-mapper line, and the read counts its place (Last)
// but never returns it as a record. OPT IN, AS ROOT: BILLET_REAL_KMSG=1, since it writes
// to the host's own log, and names device 0:0, which no pool can be.
func TestARealReadNeverTakesAProcesssLineForTheKernels(t *testing.T) {
	if os.Getenv("BILLET_REAL_KMSG") != "1" {
		t.Skip("BILLET_REAL_KMSG=1 writes a line to the host's kernel log and reads it back")
	}

	if os.Geteuid() != 0 {
		t.Skip("needs root to write the kernel's log")
	}

	before, err := Read(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}

	line := fmt.Sprintf("device-mapper: thin: 0:0: switching pool to fail mode (kmsg test %d)", os.Getpid())

	f, err := os.OpenFile("/dev/kmsg", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}

	// <6> asks for the kernel's facility (0) at level info; the kernel files a process's
	// line under the user facility whatever it asks.
	if _, err := f.WriteString("<6>" + line + "\n"); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	after, err := Read(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}

	if !after.Read || after.Last <= before.Last {
		t.Fatalf("the read after a write ends at %d, the one before at %d", after.Last, before.Last)
	}

	if !after.Holds(before.Last) {
		t.Errorf("a read right after another does not hold what followed it: %+v", after)
	}

	for _, r := range after.Records {
		if strings.Contains(r.Message, line) {
			t.Fatalf("a process's line was read as the kernel's: %+v", r)
		}
	}
}
