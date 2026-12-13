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
	"strconv"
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

	others := bytes.Index(maps, []byte("7f00c000"))
	if others < 0 {
		t.Fatal("the mappings name no mapping of the home")
	}

	if _, ok, err := mapsHold(ctx, bytes.NewReader(maps[:others]), home); ok || err != nil {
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

	// A MOUNT RECORDED AND GONE FROM THE TARGET IS COULD-NOT-TELL, never no holder.
	if _, err := (HomeHolders{Target: target, Kept: []string{}}).List(ctx, 7); err == nil {
		return errors.New("the holders of a recorded mount gone from the target were answered none")
	}

	if err := unix.Mount("tmpfs", target, "tmpfs", 0, "size=1m"); err != nil {
		return fmt.Errorf("mount a tmpfs: %w", err)
	}

	sleeper := exec.CommandContext(ctx, "sleep", "600")
	sleeper.Dir = target
	sleeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := sleeper.Start(); err != nil {
		return err
	}

	// CLOSED ONCE THE SLEEPER IS REAPED, so every check and the cleanup can each see it, and
	// how it ended read after.
	var ended error

	exited := make(chan struct{})
	go func() {
		ended = sleeper.Wait()

		close(exited)
	}()

	defer func() {
		if err := sleeper.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			fmt.Fprintf(os.Stderr, "the holder's sleeper could not be killed: %v\n", err)
		}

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
	if _, err := h.End(endCtx, id.mntID, []Holder{impostor}); err == nil {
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
	if _, err := keeping.End(endCtx, id.mntID, got[i:i+1]); err == nil {
		cancel()

		return errors.New("a holder in a kept cgroup was answered ended")
	}

	cancel()

	select {
	case <-exited:
		return errors.New("a holder in a kept cgroup was signalled")
	default:
	}

	// EVERY HOLDER'S CGROUP IS ASKED BEFORE ANY IS SIGNALLED: a kept one named after the real
	// holder refuses the end, and the real holder lives (its cgroup read from a table of the
	// test's own, as /proc would show a kept service's).
	fake, err := os.MkdirTemp("", "holders-proc-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(fake) }()

	for pid, cgroup := range map[int]string{sleeper.Process.Pid: "user.slice/session-1.scope", maxPID: "kept.service"} {
		if err := os.MkdirAll(filepath.Join(fake, strconv.Itoa(pid)), 0o755); err != nil {
			return err
		}

		if err := os.WriteFile(filepath.Join(fake, strconv.Itoa(pid), "cgroup"), []byte("0::/"+cgroup+"\n"),
			0o644); err != nil {
			return err
		}
	}

	// THE REAL HOLDER IS ITSELF IN THE TABLE, its start and its tasks the kernel's, so an end
	// that checked the kept one only beside its own signal would reach the real holder's;
	// the kept one starts at 1, as the scan named it.
	for _, name := range []string{"stat", "task"} {
		kernels := fmt.Sprintf("/proc/%d/%s", sleeper.Process.Pid, name)
		if err := os.Symlink(kernels, filepath.Join(fake, strconv.Itoa(sleeper.Process.Pid), name)); err != nil {
			return err
		}
	}

	keptStat := strconv.Itoa(maxPID) + " (kept) S " + strings.Repeat("0 ", 18) + "1\n"
	if err := os.WriteFile(filepath.Join(fake, strconv.Itoa(maxPID), "stat"), []byte(keptStat), 0o644); err != nil {
		return err
	}

	ordered := HomeHolders{Target: target, Proc: fake, Kept: []string{"kept.service"}}
	kept := Holder{PID: maxPID, User: "root", Command: "kept", Path: target, start: 1}

	if _, err := ordered.End(ctx, id.mntID, []Holder{got[i], kept}); err == nil ||
		!strings.Contains(err.Error(), "so no holder is ended") {
		return fmt.Errorf("an end with a kept holder named last = %w", err)
	}

	select {
	case <-exited:
		return errors.New("a holder was signalled before a kept one refused the end")
	default:
	}

	if _, err := h.End(ctx, id.mntID+1, got[i:i+1]); err == nil {
		return errors.New("a holder was ended as another mount's than the one found")
	}

	select {
	case <-exited:
		return errors.New("a holder asked of another mount was signalled")
	default:
	}

	endCtx, cancel = context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// A NAMED HOLDER WHOSE PID NOW STARTED AT ANOTHER TIME IS ANOTHER PROCESS, kept or not: it
	// refuses nothing, and the real holder is ended.
	reused := kept
	reused.start = 2

	if _, err := ordered.End(endCtx, id.mntID, []Holder{got[i], reused}); err != nil {
		return fmt.Errorf("End beside a holder whose pid was reused: %w", err)
	}

	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		return errors.New("the holder was not ended")
	}

	// ENDED BY THE KILL, never by anything else.
	var exit *exec.ExitError
	if !errors.As(ended, &exit) {
		return fmt.Errorf("the holder ended with %w, not a signal", ended)
	}

	if status, ok := exit.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGKILL {
		return fmt.Errorf("the holder ended as %w, not by SIGKILL", exit)
	}

	if left, err := h.List(ctx, id.mntID); err != nil || len(left) != 0 {
		return fmt.Errorf("after End the home is held by %+v, %w", left, err)
	}

	return nil
}

// A PROCESS'S MAPPINGS ARE READ THROUGH ITS FIRST TASK THAT SHOWS ANY: a leader that exited
// before its threads shows none, and a thread's mapping of the home still holds it.
func TestAMappingIsReadThroughALiveThread(t *testing.T) {
	t.Parallel()

	proc := t.TempDir()
	home := homeID{mounted: true, mntID: 1 << 40, major: 0, minor: 0xfff3}

	for tid, maps := range map[string]string{
		"50": "",
		"51": "7f00c000-7f00d000 r--s 00000000 00:fff3 77 /var/lib/billet/home/.claude/session.db\n",
	} {
		task := filepath.Join(proc, "50", "task", tid)
		if err := os.MkdirAll(filepath.Join(task, "fd"), 0o755); err != nil {
			t.Fatal(err)
		}

		for _, link := range []string{"cwd", "root"} {
			if err := os.Symlink("/", filepath.Join(task, link)); err != nil {
				t.Fatal(err)
			}
		}

		if err := os.WriteFile(filepath.Join(task, "maps"), []byte(maps), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	path, held, err := (HomeHolders{Proc: proc}).holds(t.Context(), 50, home)
	if err != nil || !held || path != "/var/lib/billet/home/.claude/session.db" {
		t.Errorf("a process whose leader shows no mappings = %q, %t, %v; want its thread's mapping", path, held, err)
	}
}
