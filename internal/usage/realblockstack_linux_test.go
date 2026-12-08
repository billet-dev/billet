package usage

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A REAL STACK IS COUNTED ONCE: a direct-io loop (as node.firecracker.root_pool's
// direct_loops attaches one) over a dm-linear device over a direct-io loop over a
// file in the test's temporary directory, written through by a process in a cgroup
// of its own. The kernel charges the write at the top loop, the dm device, the lower
// loop and, where the file is on a disk, that disk (by its whole disk where the
// filesystem is on a partition), and the reader counts it once. Root alone, and only where BILLET_TEST_USAGE_STACK=1 asks: it makes loop and
// dm devices and a cgroup, and removes them by name.
func TestARealStackedWriteIsCountedOnce(t *testing.T) {
	if os.Getenv("BILLET_TEST_USAGE_STACK") != "1" {
		t.Skip("set BILLET_TEST_USAGE_STACK=1, as root, to write through a real loop and dm stack")
	}
	if os.Geteuid() != 0 {
		t.Skip("not root")
	}

	run := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}

		return strings.TrimSpace(string(out))
	}

	backing := filepath.Join(t.TempDir(), "backing")
	const size = 256 << 20
	if err := os.WriteFile(backing, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(backing, size); err != nil {
		t.Fatal(err)
	}

	// UNDONE IN REVERSE, each said if it fails: a device left behind is the host's. Its
	// context outlives the test's, which is cancelled before cleanups run.
	undo := func(name string, args ...string) {
		t.Cleanup(func() {
			if out, err := exec.CommandContext(context.WithoutCancel(t.Context()), name, args...).CombinedOutput(); err != nil {
				t.Errorf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
			}
		})
	}

	lower := run("losetup", "--find", "--show", "--direct-io=on", backing)
	undo("losetup", "-d", lower)
	name := fmt.Sprintf("billet-usage-stack-%d", os.Getpid())
	run("dmsetup", "create", name, "--table", fmt.Sprintf("0 %d linear %s 0", size/512, lower))
	undo("dmsetup", "remove", "--retry", name)
	top := run("losetup", "--find", "--show", "--direct-io=on", "/dev/mapper/"+name)
	undo("losetup", "-d", top)

	cgroup := "/sys/fs/cgroup/" + name
	if err := os.Mkdir(cgroup, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(cgroup) })

	// 64 MiB through the top loop, O_DIRECT, then fsync'd, from inside the cgroup.
	const written = 64 << 20
	run("sh", "-c", `echo $$ > "$1/cgroup.procs" && exec dd if=/dev/zero of="$2" bs=1M count=64 oflag=direct conv=fsync status=none`,
		"sh", cgroup, top)
	run("sync")

	raw, err := os.ReadFile(filepath.Join(cgroup, "io.stat"))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("io.stat:\n%s", raw)

	// THE STACK WAS CHARGED SEVERAL TIMES, or this case proves nothing.
	devices, err := parseIOStat(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	var charged int64
	for _, d := range devices {
		charged += d.written
	}
	if charged < 3*written {
		t.Fatalf("io.stat charged %d bytes over %d devices for %d written; the stack was not charged at its layers",
			charged, len(devices), written)
	}

	s := Reader{Root: "/"}.Read(Target{CgroupDir: cgroup})
	if !s.IOOK || s.DiskWrite < written || s.DiskWrite > written+written/8 {
		t.Errorf("written %d (ok %v, bounded %v) of %d charged; want %d, each byte once", s.DiskWrite, s.IOOK,
			s.IOBounded, charged, written)
	}
	t.Logf("charged %d over %d devices; counted %s", charged, len(devices), strconv.FormatInt(s.DiskWrite, 10))
}
