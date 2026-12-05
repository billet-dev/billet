//go:build linux

package guestcheckout

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// WHAT A PROCESS HOLDS IS READ FROM WHAT THE KERNEL LISTS, never asked of the home's server:
// an open file's mount id from its fdinfo, a mapping's device from its maps line.
func TestAHoldersFilesAndMappingsAreReadFromWhatTheKernelLists(t *testing.T) {
	t.Parallel()

	if id, ok := fdinfoMount([]byte("pos:\t0\nflags:\t02100000\nmnt_id:\t412\nino:\t9\n")); !ok || id != 412 {
		t.Errorf("an fdinfo's mount = %d, %t; want 412", id, ok)
	}

	if _, ok := fdinfoMount([]byte("pos:\t0\nflags:\t0\n")); ok {
		t.Error("an fdinfo naming no mount was read as one")
	}

	home := homeID{mounted: true, mntID: 412, major: 0, minor: 0x3a}
	maps := []byte("55d0a000-55d0b000 r--p 00000000 fd:01 1234 /usr/bin/vim\n" +
		"7f00a000-7f00b000 rw-p 00000000 00:00 0 \n" +
		"7f00c000-7f00d000 r--s 00000000 00:3a 77 /var/lib/billet/home/.claude/session.db\n")

	if path, ok := mapsHold(maps, home); !ok || path != "/var/lib/billet/home/.claude/session.db" {
		t.Errorf("a mapping of the home = %q, %t", path, ok)
	}

	if _, ok := mapsHold(maps[:bytes.Index(maps, []byte("7f00c000"))], home); ok {
		t.Error("mappings of another device and an anonymous one were taken for the home's")
	}

	if !sameDevice("103:0a", homeID{major: 0x103, minor: 0x0a}) || sameDevice("00:3b", home) {
		t.Error("a mapping's device was misread")
	}
}

// A HOLDER OF A REAL MOUNT IS NAMED AND ENDED (#514), as root on a Linux host: a tmpfs mounted
// as the home, a process whose working directory is on it named, and ended through its pidfd;
// a directory that is no mount has no holders. Run on the shared Linux host.
func TestAHolderOfARealMountIsNamedAndEnded(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("mounting a home needs root; run on the shared Linux host")
	}

	target := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}

	if got, err := (HomeHolders{Target: target}).List(t.Context()); err != nil || len(got) != 0 {
		t.Fatalf("a directory that is no mount = %v, %v; want no holders", got, err)
	}

	if err := unix.Mount("tmpfs", target, "tmpfs", 0, "size=1m"); err != nil {
		t.Fatalf("mount a tmpfs: %v", err)
	}

	t.Cleanup(func() {
		if err := unix.Unmount(target, 0); err != nil {
			t.Errorf("unmount the test's tmpfs: %v", err)
		}
	})

	sleeper := exec.Command("sleep", "600")
	sleeper.Dir = target
	sleeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}

	exited := make(chan error, 1)
	go func() { exited <- sleeper.Wait() }()

	t.Cleanup(func() { _ = sleeper.Process.Kill() })

	h := HomeHolders{Target: target}

	got, err := h.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	i := slices.IndexFunc(got, func(hd Holder) bool { return hd.PID == sleeper.Process.Pid })
	if i < 0 {
		t.Fatalf("the process holding the home was not named: %+v", got)
	}

	if got[i].Command != "sleep" || got[i].User != "root" || got[i].Path != target {
		t.Errorf("the holder was named %+v", got[i])
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	if err := h.End(ctx, got[i:i+1]); err != nil {
		t.Fatalf("End: %v", err)
	}

	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the holder was not ended")
	}

	if left, err := h.List(t.Context()); err != nil || slices.ContainsFunc(left, func(hd Holder) bool {
		return hd.PID == sleeper.Process.Pid
	}) {
		t.Errorf("after End the home is held by %+v, %v", left, err)
	}
}
