package usage

import (
	"os"
	"strings"
	"testing"
)

// A LOOP'S BACKING IS STAT'D, never opened: a file on a tmpfs has nothing beneath
// it, one on a filesystem with no block device of its own that is not memory
// (procfs here, a btrfs or an overlay in its place) cannot be told, and the root,
// never a tmpfs, is a device or cannot be told, never nothing.
func TestALoopsBackingIsStatted(t *testing.T) {
	t.Parallel()

	shm, err := os.CreateTemp("/dev/shm", "billet-usage-")
	if err != nil {
		t.Skipf("no tmpfs at /dev/shm: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(shm.Name()) })
	if err := shm.Close(); err != nil {
		t.Fatal(err)
	}

	r := Reader{Root: "/"}
	if got, err := r.statBacking(shm.Name()); got != "" || err != nil {
		t.Errorf("a file on a tmpfs answered %q, %v; want nothing beneath it", got, err)
	}
	if got, err := r.statBacking("/proc/self/status"); err == nil {
		t.Errorf("a file on procfs answered %q; want could-not-tell", got)
	}
	if got, err := r.statBacking("/"); err == nil && (got == "" || strings.HasPrefix(got, "0:")) {
		t.Errorf("the root answered %q", got)
	}
}
