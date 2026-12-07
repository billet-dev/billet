//go:build linux

package kmsg

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// A PROCESS'S LINE IN THE KERNEL'S LOG IS NEVER THE KERNEL'S, on a real kernel: root
// writes one that reads as a device-mapper line, and the read counts its place (Last)
// but never returns it as a record. Root only: writing the log, and reading it where
// dmesg_restrict is set, need it.
func TestARealReadNeverTakesAProcesssLineForTheKernels(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to write the kernel's log")
	}

	before, err := Read(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}

	line := fmt.Sprintf("device-mapper: thin: 252:2: switching pool to fail mode (kmsg test %d)", os.Getpid())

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
