//go:build linux

package thinpool

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// A REAL LOOP ATTACHED IN A MOUNT NAMESPACE THAT HAS ENDED IS FOUND BY ITS BACKING DEVICE
// (#1719). A loop attached inside a namespace of its own, as billet-node's sandbox is, reads
// `/dm-<n>` from here once that namespace ended (measured on billet-testenv, kernel 7.0,
// 2026-12-09), which no `/dev/dm-<n>` match finds; the kernel's status names its backing
// device, which DetachLoops reads, and lets it go.
//
// OPT IN, AS ROOT: BILLET_REAL_THINPOOL=1. It makes a device-mapper zero device and a loop
// named for the test and removes them.
func TestARealLoopFromAnEndedNamespaceIsFoundByItsBackingDevice(t *testing.T) {
	if os.Getenv("BILLET_REAL_THINPOOL") != "1" {
		t.Skip("BILLET_REAL_THINPOOL=1 runs this against the host's device mapper")
	}

	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	name := fmt.Sprintf("billet-test-loop-%d", os.Getpid())
	if out, err := exec.CommandContext(t.Context(), "dmsetup", "create", name, "--table", "0 8192 zero").CombinedOutput(); err != nil {
		t.Fatalf("dmsetup create: %v: %s", err, out)
	}

	t.Cleanup(func() { cleanup(t, "dmsetup", "remove", "--retry", name) })

	out, err := exec.CommandContext(t.Context(), "unshare", "-m", "--propagation", "private", "losetup", "--find",
		"--show", "/dev/mapper/"+name).CombinedOutput()
	if err != nil {
		t.Fatalf("attach a loop in a namespace of its own: %v: %s", err, out)
	}

	loop := strings.TrimPrefix(strings.TrimSpace(string(out)), "/dev/")

	pool, err := New("billet-test-pool", "/dev/null", "/dev/zero", execRunner)
	if err != nil {
		t.Fatal(err)
	}

	dev, ok, err := pool.devOf(t.Context(), name)
	if err != nil || !ok {
		t.Fatalf("the device's number: %v, %v", ok, err)
	}

	// ONLY WHILE IT IS STILL THIS TEST'S: a number freed by the detach below may be another
	// session's loop by the time the cleanup runs, on a shared host.
	t.Cleanup(func() {
		if backing, bound, err := kernelLoopBacking(loop); err == nil && bound && backing == dev {
			cleanup(t, "losetup", "-d", "/dev/"+loop)
		}
	})

	backing, err := pool.readSys(loop, "backing_file")
	if err != nil {
		t.Fatal(err)
	}

	if strings.HasPrefix(backing, "/dev/") {
		t.Fatalf("the loop's backing reads %q once its namespace ended, so this proves nothing", backing)
	}

	got, bound, err := kernelLoopBacking(loop)
	if err != nil || !bound || got != dev {
		t.Fatalf("the kernel's status names %q (bound %t, %v), want the device's %s", got, bound, err, dev)
	}

	if err := pool.DetachLoops(t.Context(), name); err != nil {
		t.Fatalf("DetachLoops: %v", err)
	}

	if _, err := os.Stat("/sys/block/" + loop + "/loop/backing_file"); !os.IsNotExist(err) {
		t.Fatalf("%s is still attached after DetachLoops (%v)", loop, err)
	}
}

// THE KERNEL'S DEVICE NUMBER, READ BACK: new_encode_dev's major in bits 8 to 19 and minor in
// bits 0 to 7 and 20 up.
func TestADeviceNumberIsReadBackAsTheKernelEncodesIt(t *testing.T) {
	for _, c := range []struct {
		dev  uint64
		want string
	}{
		{0xFC01, "252:1"},
		{(300 & 0xff) | (252 << 8) | ((300 &^ 0xff) << 12), "252:300"},
		{(7 << 8) | 6, "7:6"},
	} {
		if got := decodeDev(c.dev); got != c.want {
			t.Errorf("decodeDev(%#x) = %q, want %q", c.dev, got, c.want)
		}
	}
}
