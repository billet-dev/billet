//go:build linux

package firecracker

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A SCRATCH IS MADE AND REMOVED ON A REAL KERNEL AS THE FAKES SAY (#514): losetup's JSON listing
// names its loop device by its file, plainly while the file is there and marked deleted once it
// is not; dmsetup reads its table on standard input; the kernel's own table names the mapping
// by its device-mapper name, and no longer once it is removed; the ext4 on it mounts, takes a
// file owned by another account, and holds none of it in plain in the file behind it; and the
// removal leaves no mapping, no loop device and no file.
//
// Opt-in (BILLET_REAL_SCRATCH=1), as root on a Linux host with dm_crypt loaded, on the shared
// test host only: it makes a loop device and a mapping, named from its own tag, and removes them.
// Measured passing on billet-testenv on 2026-12-06 (Ubuntu 24.04, dm_crypt loaded for the run).
func TestARealScratchIsMadeAndRemovedAsTheFakesSay(t *testing.T) {
	if os.Getenv("BILLET_REAL_SCRATCH") != "1" {
		t.Skip("set BILLET_REAL_SCRATCH=1, as root with dm_crypt loaded, to make a real scratch")
	}

	if os.Geteuid() != 0 {
		t.Fatal("a real scratch is made as root")
	}

	p := &Provider{
		scratchDir: t.TempDir(), sysBlock: "/sys/block", mapperDir: "/dev/mapper", dmCrypt: dmCryptModule,
		run: execRunner, runInput: execRunnerInput, lookPath: exec.LookPath, bootWait: time.Minute,
	}

	if err := p.ScratchReady(); err != nil {
		t.Fatalf("ScratchReady on this host: %v", err)
	}

	// A COMPUTE'S NAME OF ITS OWN, never one a node here could hold.
	instance := "billet-0e0e0e0e" + strings.Repeat("0", 20) + "514c"

	s, err := p.scratchFor(instance)
	if err != nil {
		t.Fatal(err)
	}

	// ON A CONTEXT OF ITS OWN: t.Context is canceled before a cleanup runs.
	t.Cleanup(func() {
		if err := p.removeScratch(context.WithoutCancel(t.Context()), s); err != nil {
			t.Errorf("the cleanup's removal of the scratch: %v", err)
		}
	})

	const size = 64 << 20

	if err := p.makeScratch(t.Context(), s, size); err != nil {
		t.Fatalf("makeScratch: %v", err)
	}

	if exists, err := p.mappingExists(s.Mapper); err != nil || !exists {
		t.Fatalf("the kernel's table names the mapping %s: %t, %v", s.Mapper, exists, err)
	}

	loops, err := p.scratchLoops(t.Context(), s.File)
	if err != nil || len(loops) != 1 {
		t.Fatalf("losetup's listing of the scratch's loop device = %v, %v; want one", loops, err)
	}

	t.Logf("measured: the scratch %s on %s, mapped %s", s.File, loops[0], s.Mapper)

	// THE FILESYSTEM MOUNTS AND TAKES ANOTHER ACCOUNT'S FILE, as a jailed VMM's would be.
	mnt := t.TempDir()
	if err := unix.Mount(p.scratchDevice(s), mnt, "ext4", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
		t.Fatalf("mount the scratch: %v", err)
	}

	mounted := true

	t.Cleanup(func() {
		if mounted {
			if err := unix.Unmount(mnt, 0); err != nil {
				t.Errorf("the cleanup's unmount of the scratch: %v", err)
			}
		}
	})

	if err := os.Chown(mnt, 65534, 65534); err != nil {
		t.Fatalf("give the scratch's root to another account: %v", err)
	}

	marker := []byte("billet-514-plaintext-marker-" + strings.Repeat("x", 64))
	if err := os.WriteFile(filepath.Join(mnt, "memory"), marker, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := unix.Unmount(mnt, 0); err != nil {
		t.Fatalf("unmount the scratch: %v", err)
	}

	mounted = false

	unix.Sync()

	backing, err := os.ReadFile(s.File)
	if err != nil {
		t.Fatal(err)
	}

	if bytes.Contains(backing, marker) {
		t.Error("THE SCRATCH'S FILE HOLDS PLAINTEXT: the marker written through the mapping is in it")
	}

	// A FILE REMOVED UNDER ITS LOOP DEVICE IS STILL FOUND, marked deleted.
	if err := os.Remove(s.File); err != nil {
		t.Fatal(err)
	}

	if loops, err := p.scratchLoops(t.Context(), s.File); err != nil || len(loops) != 1 {
		t.Fatalf("losetup's listing of a removed scratch's loop device = %v, %v; want one", loops, err)
	}

	if err := p.removeScratch(t.Context(), s); err != nil {
		t.Fatalf("removeScratch: %v", err)
	}

	if exists, err := p.mappingExists(s.Mapper); err != nil || exists {
		t.Errorf("the kernel's table after the removal names the mapping: %t, %v", exists, err)
	}

	if loops, err := p.scratchLoops(t.Context(), s.File); err != nil || len(loops) != 0 {
		t.Errorf("losetup's listing after the removal = %v, %v; want none", loops, err)
	}
}
