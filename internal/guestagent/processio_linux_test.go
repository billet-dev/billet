package guestagent

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// ioParent is the comm the helper process takes, so its row is its own.
const ioParent = "billetioparent"

// TestIOParentHelper is the parent the real test walks, run as this test binary
// again: it takes ioParent as its comm, says ready, and on "go" forks a child that
// writes and fsyncs 16 MiB, reaps it, says done, and waits for its stdin to close.
func TestIOParentHelper(t *testing.T) {
	if os.Getenv("BILLET_IO_PARENT_DIR") == "" {
		t.Skip("the real test's helper")
	}

	// THE LEADER'S COMM, which /proc/<pid>/stat names the process by, whichever
	// thread writes it.
	if err := os.WriteFile("/proc/self/comm", []byte(ioParent), 0); err != nil {
		os.Exit(3)
	}
	in := bufio.NewReader(os.Stdin)
	if _, err := os.Stdout.WriteString("ready\n"); err != nil {
		os.Exit(4)
	}
	if line, err := in.ReadString('\n'); err != nil || line != "go\n" {
		os.Exit(4)
	}
	dd := exec.CommandContext(t.Context(), "dd", "if=/dev/zero",
		"of="+filepath.Join(os.Getenv("BILLET_IO_PARENT_DIR"), "child"), "bs=1M", "count=16", "conv=fsync", "status=none")
	if err := dd.Run(); err != nil {
		os.Exit(5)
	}
	if _, err := os.Stdout.WriteString("done\n"); err != nil {
		os.Exit(6)
	}
	// HELD until the test has walked, which closing stdin says.
	if _, err := io.Copy(io.Discard, in); err != nil {
		os.Exit(7)
	}
	os.Exit(0)
}

// A REAL CHILD'S WRITES ARE ITS PARENT'S ONLY AS A WHOLE: on the running kernel, a
// parent that writes nothing and reaps a child that wrote 16 MiB shows the 16 MiB in
// /proc/<pid>/io and none of it in its threads'. Root alone, since every process's
// io is read, and only where BILLET_TEST_GUEST_IO=1 asks.
func TestARealReapedChildIsInItsParentsWholeAndNotItsThreads(t *testing.T) {
	if os.Getenv("BILLET_TEST_GUEST_IO") != "1" {
		t.Skip("set BILLET_TEST_GUEST_IO=1, as root, to walk this host's /proc around a real reap")
	}
	if os.Geteuid() != 0 {
		t.Skip("not root: another account's /proc/<pid>/io cannot be read")
	}

	// ITS CONTEXT OUTLIVES THE TEST'S, which is cancelled before the cleanup that
	// closes the helper's stdin and waits for it.
	helper := exec.CommandContext(context.WithoutCancel(t.Context()), os.Args[0], "-test.run=^TestIOParentHelper$",
		"-test.count=1")
	helper.Env = append(os.Environ(), "BILLET_IO_PARENT_DIR="+t.TempDir())
	stdin, err := helper.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stdin.Close(); err != nil {
			t.Error(err)
		}
		if err := helper.Wait(); err != nil {
			t.Errorf("the helper: %v", err)
		}
	})
	out := bufio.NewScanner(stdout)
	if !out.Scan() || out.Text() != "ready" {
		t.Fatalf("the helper said %q, want ready", out.Text())
	}

	log, _ := discardLog()
	threads := newCollector(ProcFS("/proc"), log)
	threads.measureProcessIO(true)
	whole := wholeCollector(ProcFS("/proc"), log)
	now := time.Now()
	walkAt(threads, now, false)
	walkAt(whole, now, false)

	if _, err := stdin.Write([]byte("go\n")); err != nil {
		t.Fatal(err)
	}
	if !out.Scan() || out.Text() != "done" {
		t.Fatalf("the helper said %q, want done", out.Text())
	}

	walkAt(threads, now.Add(2*time.Second), false)
	walkAt(whole, now.Add(2*time.Second), false)

	const written = 16 << 20
	if got := rowsOf(t, whole)[ioParent]; got.WriteBytes < written {
		t.Errorf("as a whole the parent wrote %d; want at least %d, the child it reaped", got.WriteBytes, written)
	}
	got, ok := rowsOf(t, threads)[ioParent]
	if !ok {
		t.Fatalf("the walk by threads has no row for %s", ioParent)
	}
	if got.WriteBytes >= written/16 {
		t.Errorf("by its threads the parent wrote %d; want nearly nothing, never its child's %d", got.WriteBytes,
			written)
	}
}
