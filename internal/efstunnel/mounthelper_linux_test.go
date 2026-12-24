//go:build linux

package efstunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// mountHelperEnv carries one mountRequest to the test binary run as its helper.
const mountHelperEnv = "BILLET_EFS_MOUNT_HELPER"

// mountRequest is one mount for a helper process to make, look at and end.
type mountRequest struct {
	Source, Dir, FSType, Opts string
	// Hold leaves the helper holding its mount until it is killed, having written what it saw
	// to the file it names.
	Hold string
}

// mountSeen is what the helper saw: why mount(2) refused, or the root of what it mounted
// and a file it made and removed there; Failed is anything else that went wrong.
type mountSeen struct {
	Refused string
	RootUID uint32
	// RootMode is the root's permission bits.
	RootMode uint32
	MadeUID  uint32
	Failed   string
}

// mountInHelper makes req's mount in a process of its own, in a mount namespace of its own,
// and joins it before it answers: nothing of it is left mounted or running, a mount(2) that
// succeeds late among it, whatever becomes of the call. A mount that did not answer within
// bound is context.DeadlineExceeded, which proves nothing.
func mountInHelper(ctx context.Context, req mountRequest, bound time.Duration) (mountSeen, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return mountSeen{}, err
	}

	self, err := os.Executable()
	if err != nil {
		return mountSeen{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	// KILLED AT THE BOUND AND WAITED FOR: a task in a soft NFS mount's wait is ended by a
	// fatal signal, and its namespace ends with it.
	cmd := exec.CommandContext(ctx, self, "-test.run=^TestMountHelperProcess$", "-test.v=false")
	cmd.Env = append(os.Environ(), mountHelperEnv+"="+string(raw))
	cmd.SysProcAttr = &syscall.SysProcAttr{Unshareflags: syscall.CLONE_NEWNS, Pdeathsig: syscall.SIGKILL}

	out, err := cmd.Output()
	if ctx.Err() != nil {
		return mountSeen{}, fmt.Errorf("the mount did not answer: %w", ctx.Err())
	}

	if err != nil {
		return mountSeen{}, fmt.Errorf("the mount's helper: %w: %s", err, out)
	}

	first, _, _ := strings.Cut(string(out), "\n")

	var seen mountSeen
	if err := json.Unmarshal([]byte(first), &seen); err != nil {
		return mountSeen{}, fmt.Errorf("the mount's helper answered %q: %w", out, err)
	}

	if seen.Failed != "" {
		return seen, errors.New(seen.Failed)
	}

	return seen, nil
}

// TestMountHelperProcess is no test: it is what mountInHelper runs, and does nothing unless
// asked.
func TestMountHelperProcess(t *testing.T) {
	raw := os.Getenv(mountHelperEnv)
	if raw == "" {
		t.Skip("run only as mountInHelper's process")
	}

	var req mountRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}

	seen := req.mountAndLook()

	line, err := json.Marshal(seen)
	if err != nil {
		t.Fatal(err)
	}

	if req.Hold != "" {
		if err := os.WriteFile(req.Hold, line, 0o600); err != nil {
			t.Fatal(err)
		}

		time.Sleep(time.Hour)
	}

	fmt.Println(string(line))
}

func (req mountRequest) mountAndLook() mountSeen {
	if err := unix.Mount(req.Source, req.Dir, req.FSType, 0, req.Opts); err != nil {
		return mountSeen{Refused: "mount(2): " + err.Error()}
	}

	var seen mountSeen

	var st syscall.Stat_t
	if err := syscall.Stat(req.Dir, &st); err != nil {
		seen.Failed = "stat the mount's root: " + err.Error()

		return seen
	}

	seen.RootUID, seen.RootMode = st.Uid, st.Mode&0o777

	made := filepath.Join(req.Dir, fmt.Sprintf("billet-live-%d", time.Now().UnixNano()))
	if err := os.WriteFile(made, []byte("home"), 0o600); err != nil {
		seen.Failed = "write in the mount: " + err.Error()

		return seen
	}

	if err := syscall.Stat(made, &st); err != nil {
		seen.Failed = "stat the file made in the mount: " + err.Error()
	}

	seen.MadeUID = st.Uid

	// NOTHING IS LEFT IN THE OWNER'S HOME, which outlives this process.
	if err := os.Remove(made); err != nil {
		seen.Failed = "remove the file made in the mount: " + err.Error()
	}

	if req.Hold != "" {
		return seen
	}

	if err := unix.Unmount(req.Dir, unix.MNT_FORCE); err != nil {
		seen.Failed = "unmount: " + err.Error()
	}

	return seen
}

// A HELPER'S MOUNT IS SEEN BY IT ALONE AND ENDS WITH IT: one that answers says what it saw,
// one that never answers is killed and joined, and neither leaves a mount at the directory.
// Needs root, for a mount namespace, and makes no mount in the test's own.
func TestAHelpersMountEndsWithIt(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("a mount namespace needs root")
	}

	unmounted := func(dir string) {
		t.Helper()

		raw, err := os.ReadFile("/proc/self/mountinfo")
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(string(raw), " "+dir+" ") {
			t.Errorf("a helper's mount at %s is seen outside it", dir)
		}
	}

	dir := t.TempDir()

	seen, err := mountInHelper(t.Context(), mountRequest{Source: "none", Dir: dir, FSType: "tmpfs",
		Opts: "mode=0700,uid=4242"}, time.Minute)
	if err != nil || seen.Refused != "" || seen.RootUID != 4242 || seen.RootMode != 0o700 || seen.MadeUID != 0 {
		t.Errorf("a tmpfs of uid 4242 at 0700 was seen as %+v, %v", seen, err)
	}

	unmounted(dir)

	seen, err = mountInHelper(t.Context(), mountRequest{Source: "none", Dir: dir, FSType: "billet-no-such-fs"},
		time.Minute)
	if err != nil || !strings.Contains(seen.Refused, unix.ENODEV.Error()) {
		t.Errorf("a filesystem the kernel has none of answered %+v, %v, want its refusal", seen, err)
	}

	// ONE STILL MOUNTED WHEN IT IS KILLED, which its own record of the mount proves, and unseen
	// here meanwhile.
	report := filepath.Join(t.TempDir(), "seen")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	joined := make(chan error, 1)

	go func() {
		_, err := mountInHelper(ctx, mountRequest{Source: "none", Dir: dir, FSType: "tmpfs", Opts: "mode=0700,uid=4242",
			Hold: report}, time.Minute)
		joined <- err
	}()

	var held mountSeen

	for {
		raw, err := os.ReadFile(report)
		if err == nil && json.Unmarshal(raw, &held) == nil {
			break
		}

		select {
		case err := <-joined:
			t.Fatalf("the helper holding its mount ended first: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}

	if held.Refused != "" || held.Failed != "" || held.RootUID != 4242 {
		t.Fatalf("the helper holding its mount saw %+v, so this proves nothing", held)
	}

	unmounted(dir)
	cancel()

	if err := <-joined; !errors.Is(err, context.Canceled) {
		t.Errorf("a mount that never answered gave %v, want its caller's end", err)
	}

	unmounted(dir)
}
