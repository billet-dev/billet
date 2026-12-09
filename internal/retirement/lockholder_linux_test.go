//go:build linux

package retirement

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// lockerHelperEnv makes the test binary, run again, take the lock its value names and
// hold it until its standing input closes.
const lockerHelperEnv = "BILLET_TEST_LOCKER_HELPER"

// TestLockerHelper is the child that holds the lock; run by itself it does nothing.
func TestLockerHelper(t *testing.T) {
	path := os.Getenv(lockerHelperEnv)
	if path == "" {
		t.Skip("the locker helper runs only as a child of TestAWaitThatEndsNamesTheLocker")
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stdout.WriteString("locked\n"); err != nil {
		t.Fatal(err)
	}

	// HELD UNTIL THE PARENT CLOSES OUR INPUT, which ends this read at EOF.
	if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
}

// A WAIT THAT ENDS NAMES WHO LOCKED IT (#1776), read from the kernel: another process takes
// the lock, and a wait on the same file ends naming that process's pid, never the waiter's,
// still a deadline exceeded underneath.
func TestAWaitThatEndsNamesTheLocker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authority.lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// NOT t.Context(), which ends before the cleanup that closes the helper's input runs.
	child := exec.CommandContext(context.WithoutCancel(t.Context()), os.Args[0], "-test.run=^TestLockerHelper$")
	child.Env = append(os.Environ(), lockerHelperEnv+"="+path)

	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}

	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stdin.Close(); err != nil {
			t.Errorf("close the helper's input: %v", err)
		}

		if err := child.Wait(); err != nil {
			t.Errorf("the helper ended with %v", err)
		}
	})

	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || strings.TrimSpace(line) != "locked" {
		t.Fatalf("the helper said %q, %v; want it to have locked the file", line, err)
	}

	waiter, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = waiter.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	err = FlockUnder(ctx, waiter, 10*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a wait on a held lock answered %v, want its deadline exceeded", err)
	}

	locker := "pid " + strconv.Itoa(child.Process.Pid) + " ("
	if !strings.Contains(err.Error(), locker) || strings.Contains(err.Error(), "pid "+strconv.Itoa(os.Getpid())+" ") {
		t.Fatalf("the wait ended with %q, want it to name the helper (%s), not the waiter", err, locker)
	}
}
