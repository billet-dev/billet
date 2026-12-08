//go:build linux

package thinpool

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// A REAL DIRECT-I/O LOOP OVER A REAL DEVICE-MAPPER DEVICE (#1498): attached, it is proved over
// the device and doing direct I/O, and holds the device open; a pool of another process (a
// node restarted after a crash, which has no record of it) finds it by the kernel's listing
// alone; while something holds the loop open its detach is ErrLoopHeld and the device cannot
// be removed; once let go the loop is gone, the device's open count reads 0 and it is removed.
// Opt in, as root: BILLET_REAL_THINPOOL=1.
func TestARealDirectLoopIsFoundAndLetGoByTheKernelsListing(t *testing.T) {
	if os.Getenv("BILLET_REAL_THINPOOL") != "1" {
		t.Skip("BILLET_REAL_THINPOOL=1 runs this against the host's device mapper")
	}

	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	ctx := t.Context()
	dev := loop(t, t.TempDir(), "backing", 64<<20, false)

	sectors, err := execRunner(ctx, "blockdev", "--getsz", dev)
	if err != nil {
		t.Fatal(err)
	}

	name := fmt.Sprintf("billet-test-dloop-%d", os.Getpid())
	if _, err := execRunner(ctx, "dmsetup", "create", name, "--table",
		"0 "+strings.TrimSpace(string(sectors))+" linear "+dev+" 0"); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { cleanup(t, "dmsetup", "remove", "--retry", name) })

	pool := func() *Pool {
		t.Helper()

		p, err := New("billet-test-pool", "/dev/test-meta", "/dev/test-data", execRunner)
		if err != nil {
			t.Fatal(err)
		}

		return p
	}

	open := func() string {
		t.Helper()

		out, err := execRunner(ctx, "dmsetup", "info", "-c", "--noheadings", "-o", "open", name)
		if err != nil {
			t.Fatal(err)
		}

		return strings.TrimSpace(string(out))
	}

	loopDev, err := pool().AttachDirectLoop(ctx, name)
	if err != nil {
		t.Fatalf("AttachDirectLoop: %v", err)
	}

	// LET GO ON A FAILURE TOO, before the device's removal (cleanups run last first).
	t.Cleanup(func() { cleanup(t, "losetup", "-d", loopDev) })

	if got := open(); got != "1" {
		t.Fatalf("the device with a loop over it reads open count %s, want 1", got)
	}

	// HELD OPEN, as a VMM holds it: a restarted node's pool finds it, cannot let it go, and the
	// kernel will not remove the device.
	held, err := os.Open(loopDev)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = held.Close() })

	if err := pool().DetachLoops(ctx, name); !errors.Is(err, ErrLoopHeld) {
		t.Fatalf("the detach of a loop held open answered %v, want ErrLoopHeld", err)
	}

	if _, err := execRunner(ctx, "dmsetup", "remove", name); err == nil {
		t.Fatal("device-mapper removed a device a held loop is over")
	}

	if err := held.Close(); err != nil {
		t.Fatal(err)
	}

	// THE LAST CLOSE LETS IT GO, its detach having been deferred to it; the listing proves it.
	if err := pool().DetachLoops(ctx, name); err != nil {
		t.Fatalf("the detach once the loop was let go answered %v, want none", err)
	}

	// THE LOOP'S HOLD ON THE DEVICE GOES A MOMENT AFTER IT LEAVES THE LISTING, which is why
	// every discard and removal waits for the count to read 0 (closed, openSettle).
	settled(t, open)

	// AND A LOOP NOTHING HOLDS GOES AT ONCE.
	again, err := pool().AttachDirectLoop(ctx, name)
	if err != nil {
		t.Fatalf("AttachDirectLoop again: %v", err)
	}

	t.Cleanup(func() { cleanup(t, "losetup", "-d", again) })

	if err := pool().DetachLoops(ctx, name); err != nil {
		t.Fatalf("the detach of a loop nothing holds answered %v", err)
	}

	settled(t, open)
}

// settled waits, for at most openSettle, for open to read 0, and logs how long it took.
func settled(t *testing.T, open func() string) {
	t.Helper()

	start := time.Now()
	for open() != "0" {
		if time.Since(start) > openSettle {
			t.Fatalf("the device's open count read %s for %v after its loop was let go", open(), openSettle)
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Logf("the device's open count read 0 %v after its loop was let go", time.Since(start).Round(time.Millisecond))
}
