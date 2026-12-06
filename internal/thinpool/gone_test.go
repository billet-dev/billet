package thinpool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// dmsetupAnswering is a runner whose `dmsetup table` answers err.
func dmsetupAnswering(err error) Runner {
	return func(_ context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "dmsetup" || len(args) != 2 || args[0] != "table" || args[1] != PoolName {
			return nil, errors.New("unexpected command " + bin)
		}

		if err != nil {
			return nil, err
		}

		return []byte("0 100 thin-pool 259:1 259:2 128 32768 1 error_if_no_space\n"), nil
	}
}

// A POOL'S DRIVE IS GONE ONLY ON PROOF (#1579): each device resolving to nothing, or to a
// node the kernel lists no block device for, and device-mapper holding no pool of the
// name. A device the kernel still lists, or a pool still loaded, is ErrNotGone; a
// device-mapper that answers anything else is could-not-tell, never gone.
func TestADrivesAbsenceIsProved(t *testing.T) {
	sys := t.TempDir()
	dev := t.TempDir()

	saved := sysfsRoot
	sysfsRoot = sys

	t.Cleanup(func() { sysfsRoot = saved })

	listed := filepath.Join(dev, "nvme1n1p1")
	stale := filepath.Join(dev, "nvme1n1p2")
	dangling := filepath.Join(dev, "by-id-dangling")

	for _, p := range []string{listed, stale} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink(filepath.Join(dev, "nvme9n1p1"), dangling); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(sys, "class", "block", "nvme1n1p1"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(sys, "class", "block", "nvme1n1p1", "dev"), []byte("259:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	noPool := errors.New("device-mapper: table ioctl on billet-roots failed: No such device or address")
	absent := filepath.Join(dev, "by-id-absent")

	if err := ProveGone(t.Context(), dmsetupAnswering(noPool), dangling, absent); err != nil {
		t.Fatalf("a dangling link and an absent path, no pool loaded: %v", err)
	}

	if err := ProveGone(t.Context(), dmsetupAnswering(noPool), stale, absent); err != nil {
		t.Fatalf("a node the kernel lists no device for: %v", err)
	}

	if err := ProveGone(t.Context(), dmsetupAnswering(noPool), dangling, listed); !errors.Is(err, ErrNotGone) {
		t.Fatalf("a device the kernel still lists answered %v, want ErrNotGone", err)
	}

	if err := ProveGone(t.Context(), dmsetupAnswering(nil), dangling, absent); !errors.Is(err, ErrNotGone) {
		t.Fatalf("a pool still loaded answered %v, want ErrNotGone", err)
	}

	err := ProveGone(t.Context(), dmsetupAnswering(errors.New("dmsetup: permission denied")), dangling, absent)
	if err == nil || errors.Is(err, ErrNotGone) {
		t.Fatalf("a device-mapper that could not answer answered %v, want could-not-tell", err)
	}

	// A LINK THAT CANNOT BE FOLLOWED IS NOT A DRIVE GONE.
	loop := filepath.Join(dev, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}

	if err := ProveGone(t.Context(), dmsetupAnswering(noPool), loop, absent); err == nil || errors.Is(err, ErrNotGone) {
		t.Fatalf("a link that loops answered %v, want could-not-tell", err)
	}
}
