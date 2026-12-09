//go:build linux

package retirement

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A WAIT THAT ENDS NAMES WHO HOLDS THE LOCK (#1776), read from the kernel: one descriptor of
// a file takes its flock, and a wait on another open of the same file ends naming this
// process's pid and command.
func TestAWaitThatEndsNamesTheLocksHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authority.lock")

	held, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })

	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	waiter, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = waiter.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	err = FlockUnder(ctx, waiter, 10*time.Millisecond)
	if err == nil {
		t.Fatal("a wait on a held lock took it")
	}

	exe, rerr := os.Executable()
	if rerr != nil {
		t.Fatal(rerr)
	}

	want := "pid " + strconv.Itoa(os.Getpid()) + " ("
	if !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), filepath.Base(exe)) {
		t.Fatalf("the wait ended with %q, want it to name %s and this test's command", err, want)
	}
}
