//go:build linux

package guestcheckout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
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

	ctx := t.Context()

	if path, ok, err := mapsHold(ctx, bytes.NewReader(maps), home); err != nil || !ok ||
		path != "/var/lib/billet/home/.claude/session.db" {
		t.Errorf("a mapping of the home = %q, %t, %v", path, ok, err)
	}

	if _, ok, err := mapsHold(ctx, bytes.NewReader(maps[:bytes.Index(maps, []byte("7f00c000"))]), home); ok ||
		err != nil {
		t.Errorf("mappings of another device and an anonymous one were taken for the home's (%v)", err)
	}

	// A MAPPINGS FILE NOT READ WHOLE IS COULD-NOT-TELL, never no mapping of the home.
	cut := io.MultiReader(bytes.NewReader(maps[:40]), iotest.ErrReader(errors.New("the read was cut short")))
	if _, ok, err := mapsHold(ctx, cut, home); ok || err == nil {
		t.Errorf("mappings that could not be read whole = %t, %v", ok, err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()

	if _, ok, err := mapsHold(cancelled, bytes.NewReader(maps), home); ok || !errors.Is(err, context.Canceled) {
		t.Errorf("mappings read past their bound = %t, %v", ok, err)
	}

	if !sameDevice("103:0a", homeID{major: 0x103, minor: 0x0a}) || sameDevice("00:3b", home) {
		t.Error("a mapping's device was misread")
	}
}

// A HOLDER OF A REAL MOUNT IS NAMED AND ENDED (#514), as root on a Linux host, in a mount
// namespace of the test's own that dies with the thread that made it, so nothing is mounted
// in the host's: a tmpfs mounted as the home, a process whose working directory is on it
// named with its account and command, ended through its pidfd once proved the same process,
// never while it runs in a cgroup the barrier keeps, and never asked of another mount than
// the one found; and a directory that is no mount holding no one. Run on the shared Linux
// host.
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

	if got, err := (HomeHolders{Target: target, Kept: []string{}}).List(ctx, 0); err != nil || len(got) != 0 {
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

	// CLOSED ONCE THE SLEEPER IS REAPED, so every check and the cleanup can each see it.
	exited := make(chan struct{})
	go func() {
		_ = sleeper.Wait()

		close(exited)
	}()

	defer func() {
		_ = sleeper.Process.Kill()
		<-exited
	}()

	h := HomeHolders{Target: target, Kept: []string{}}

	id, err := h.identify()
	if err != nil || !id.mounted {
		return fmt.Errorf("the tmpfs was not found mounted: %w", err)
	}

	// ANOTHER MOUNT THAN THE ONE FOUND: refused, never that mount's holders.
	if _, err := h.List(ctx, id.mntID+1); err == nil {
		return errors.New("the holders of another mount than the one found were listed")
	}

	got, err := h.List(ctx, id.mntID)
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
	if err := h.End(endCtx, id.mntID, []Holder{impostor}); err == nil {
		cancel()

		return errors.New("End answered nothing holds the home while the real holder runs")
	}

	cancel()

	select {
	case <-exited:
		return errors.New("a process named with another start time was signalled")
	default:
	}

	// A HOLDER IN A CGROUP THE BARRIER KEEPS IS NEVER ENDED, and the end is refused.
	own, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", sleeper.Process.Pid))
	if err != nil {
		return err
	}

	keeping := h
	keeping.Kept = []string{strings.TrimPrefix(strings.TrimSpace(string(own)), "0::/")}

	endCtx, cancel = context.WithTimeout(ctx, 500*time.Millisecond)
	if err := keeping.End(endCtx, id.mntID, got[i:i+1]); err == nil {
		cancel()

		return errors.New("a holder in a kept cgroup was answered ended")
	}

	cancel()

	select {
	case <-exited:
		return errors.New("a holder in a kept cgroup was signalled")
	default:
	}

	if err := h.End(ctx, id.mntID+1, got[i:i+1]); err == nil {
		return errors.New("a holder was ended as another mount's than the one found")
	}

	select {
	case <-exited:
		return errors.New("a holder asked of another mount was signalled")
	default:
	}

	endCtx, cancel = context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := h.End(endCtx, id.mntID, got[i:i+1]); err != nil {
		return fmt.Errorf("End: %w", err)
	}

	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		return errors.New("the holder was not ended")
	}

	if left, err := h.List(ctx, id.mntID); err != nil || len(left) != 0 {
		return fmt.Errorf("after End the home is held by %+v, %w", left, err)
	}

	return nil
}
