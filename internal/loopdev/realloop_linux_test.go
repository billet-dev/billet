//go:build linux

package loopdev

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A REAL LOOP IS LET GO ONLY WHILE IT IS OVER THE DEVICE ITS STATUS NAMED, ON THE DESCRIPTOR
// THAT READ IT (#1837): a loop over a device-mapper device reads that device's number, is left
// attached when asked to let go of another, and is let go when asked of its own, at its last
// close while another holds it open, as `losetup -d` lets go; a loop over a regular file reads
// no device of its own.
//
// OPT IN, AS ROOT: BILLET_REAL_LOOPDEV=1. It makes a device-mapper zero device, a file and two
// loops named for the test, and removes them.
func TestARealLoopIsLetGoOnlyWhileOverTheDeviceItsStatusNamed(t *testing.T) {
	if os.Getenv("BILLET_REAL_LOOPDEV") != "1" {
		t.Skip("BILLET_REAL_LOOPDEV=1 runs this against the host's loop devices and device mapper")
	}

	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	name := fmt.Sprintf("billet-test-loopdev-%d", os.Getpid())
	run(t, "dmsetup", "create", name, "--table", "0 8192 zero")
	t.Cleanup(func() { cleanup(t, "dmsetup", "remove", "--retry", name) })

	dev := strings.TrimSpace(run(t, "dmsetup", "info", "-c", "--noheadings", "-o", "major,minor", name))
	loop := attach(t, "/dev/mapper/"+name, dev)

	got, bound, err := Backing(loop)
	if err != nil || !bound || got != dev {
		t.Fatalf("Backing(%s) = %q, %t, %v; want the device's %s", loop, got, bound, err, dev)
	}

	if detached, err := DetachIfOver(loop, "1:1"); err != nil || detached {
		t.Fatalf("asked to let go of %s over 1:1: %t, %v; want it left", loop, detached, err)
	}

	if _, bound, err := Backing(loop); err != nil || !bound {
		t.Fatalf("%s after a refused detach: bound %t, %v; want still attached", loop, bound, err)
	}

	held, err := os.Open(loop)
	if err != nil {
		t.Fatal(err)
	}

	if detached, err := DetachIfOver(loop, dev); err != nil || !detached {
		_ = held.Close()

		t.Fatalf("asked to let go of %s over its own device: %t, %v", loop, detached, err)
	}

	if _, bound, err := Backing(loop); err != nil || !bound {
		_ = held.Close()

		t.Fatalf("%s while still held open: bound %t, %v; want attached until its last close", loop, bound, err)
	}

	if err := held.Close(); err != nil {
		t.Fatal(err)
	}

	gone(t, loop)

	file := filepath.Join(t.TempDir(), "backing")
	if err := os.WriteFile(file, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}

	fileLoop := attach(t, file, NoBacking)
	if got, bound, err := Backing(fileLoop); err != nil || !bound || got != NoBacking {
		t.Fatalf("Backing(%s) over a file = %q, %t, %v; want %s", fileLoop, got, bound, err, NoBacking)
	}

	if detached, err := DetachIfOver(fileLoop, NoBacking); err != nil || !detached {
		t.Fatalf("asked to let go of %s over a file: %t, %v", fileLoop, detached, err)
	}

	gone(t, fileLoop)
}

// attach attaches a loop over backing and answers its path, detached in the cleanup only while
// it is still over want: a number freed by the test may be another session's loop by then.
func attach(t *testing.T, backing, want string) string {
	t.Helper()

	loop := strings.TrimSpace(run(t, "losetup", "--find", "--show", backing))
	t.Cleanup(func() {
		if _, err := DetachIfOver(loop, want); err != nil && !errors.Is(err, os.ErrNotExist) &&
			!errors.Is(err, ErrSettling) {
			t.Errorf("cleanup: %v", err)
		}
	})

	return loop
}

// gone waits for the loop at path to be bound to nothing, as its autoclear's teardown is
// asynchronous.
func gone(t *testing.T, path string) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)

	for {
		_, bound, err := Backing(path)
		if err == nil && !bound {
			return
		}

		if (err != nil && !errors.Is(err, ErrSettling)) || time.Now().After(deadline) {
			t.Fatalf("%s is still attached after its detach and last close (bound %t, %v)", path, bound, err)
		}

		time.Sleep(20 * time.Millisecond)
	}
}

func run(t *testing.T, name string, args ...string) string {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v: %s", name, strings.Join(args, " "), err, out)
	}

	return string(out)
}

func cleanup(t *testing.T, name string, args ...string) {
	t.Helper()

	// NOT t.Context() ITSELF, which is cancelled before cleanups run.
	if out, err := exec.CommandContext(context.WithoutCancel(t.Context()), name, args...).CombinedOutput(); err != nil {
		t.Errorf("cleanup %s %s: %v: %s", name, strings.Join(args, " "), err, out)
	}
}
