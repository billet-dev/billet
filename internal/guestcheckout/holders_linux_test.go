//go:build linux

package guestcheckout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A MAPPING'S DEVICE IS READ FROM WHAT THE KERNEL LISTS, never asked of the home's server.
func TestAMappingsDeviceIsReadFromWhatTheKernelLists(t *testing.T) {
	t.Parallel()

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

// A HOLDER OF A REAL MOUNT IS NAMED AND ENDED (#514), as root on a Linux host, in a mount
// namespace of the test's own that dies with the thread that made it, so nothing is mounted
// in the host's: a tmpfs mounted as the home, a process whose working directory is on it
// named with its account and command, ended through its pidfd once proved the same process,
// and a directory that is no mount holding no one. Run on the shared Linux host.
func TestAHolderOfARealMountIsNamedAndEnded(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("mounting a home needs root; run on the shared Linux host")
	}

	target := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}

	errs := make(chan error, 1)

	go func() {
		// NEVER UNLOCKED: the thread ends with this goroutine, and its namespace with it.
		runtime.LockOSThread()

		errs <- holderRun(t.Context(), target)
	}()

	if err := <-errs; err != nil {
		t.Fatal(err)
	}
}

// holderRun is the real holder test, on a thread in a mount namespace of its own.
func holderRun(ctx context.Context, target string) error {
	if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
		return fmt.Errorf("unshare the mount namespace: %w", err)
	}

	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make the namespace's mounts private: %w", err)
	}

	if got, err := (HomeHolders{Target: target}).List(ctx); err != nil || len(got) != 0 {
		return fmt.Errorf("a directory that is no mount = %v, %w; want no holders", got, err)
	}

	if err := unix.Mount("tmpfs", target, "tmpfs", 0, "size=1m"); err != nil {
		return fmt.Errorf("mount a tmpfs: %w", err)
	}

	sleeper := exec.Command("sleep", "600")
	sleeper.Dir = target
	sleeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := sleeper.Start(); err != nil {
		return err
	}

	exited := make(chan error, 1)
	go func() { exited <- sleeper.Wait() }()

	defer func() {
		_ = sleeper.Process.Kill()
		<-exited
	}()

	h := HomeHolders{Target: target}

	got, err := h.List(ctx)
	if err != nil {
		return err
	}

	i := slices.IndexFunc(got, func(hd Holder) bool { return hd.PID == sleeper.Process.Pid })
	if i < 0 {
		return fmt.Errorf("the process holding the home was not named: %+v", got)
	}

	if got[i].Command != "sleep" || got[i].User != "root" || got[i].Path != target || got[i].start == 0 {
		return fmt.Errorf("the holder was named %+v", got[i])
	}

	// A HOLDER NAMED WITH ANOTHER START TIME IS ANOTHER PROCESS, and is never signalled.
	impostor := got[i]
	impostor.start++

	endCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	if err := h.End(endCtx, []Holder{impostor}); err == nil {
		cancel()

		return errors.New("End answered nothing holds the home while the real holder runs")
	}

	cancel()

	select {
	case <-exited:
		return errors.New("a process named with another start time was signalled")
	default:
	}

	endCtx, cancel = context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := h.End(endCtx, got[i:i+1]); err != nil {
		return fmt.Errorf("End: %w", err)
	}

	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		return errors.New("the holder was not ended")
	}

	exited <- nil

	if left, err := h.List(ctx); err != nil || len(left) != 0 {
		return fmt.Errorf("after End the home is held by %+v, %w", left, err)
	}

	return nil
}
