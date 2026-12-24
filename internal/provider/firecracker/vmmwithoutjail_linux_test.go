//go:build linux

package firecracker

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/provider"
)

// A JAIL REMOVED UNDER A RUNNING PROCESS, ON A REAL CGROUP (#1212): the process is in a cgroup beneath
// the instance's own, whose cgroup.procs is then empty, and neither a find nor a destroy calls it gone
// until it has ended.
func TestAJailRemovedUnderARunningProcessIsNoVMMGone(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root in the host's cgroup namespace, which makes the cgroup")
	}

	// THE HARNESS'S PROVIDER, READING THIS HOST'S HIERARCHY AS New LEAVES IT.
	fresh := newHarness(t).p
	fresh.cgroupStateFn = fresh.cgroupStateOf
	fresh.procMountInfoPath = "/proc/self/mountinfo"
	fresh.cgroupNS = os.Readlink
	fresh.mountIDFn = mountIDOf

	root, _, err := fresh.cgroupRoot()
	if err != nil {
		t.Skipf("this process does not see the host's cgroup v2 hierarchy: %v", err)
	}

	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}

	// NAMED AS NO JAILER'S BUT THIS TEST'S, and still one the provider reads.
	id := provider.InstanceName(hex.EncodeToString(random[:]))
	execDir := filepath.Join(root, "firecracker-billet-test-"+hex.EncodeToString(random[:4]))
	cgroup := filepath.Join(execDir, id)
	child := filepath.Join(cgroup, "vcpu")

	for _, dir := range []string{execDir, cgroup, child} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			if err := removeEmptiedCgroup(dir, os.Remove, time.Sleep, cgroupReleaseWait); err != nil {
				t.Errorf("the test's cgroup %s was left: %v", dir, err)
			}
		})
	}

	in, err := os.Open(child)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()

	cmd := exec.CommandContext(t.Context(), "sleep", "60")
	// KILLED WITH THIS TEST'S THREAD, whatever ends the test binary.
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)

	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(in.Fd()), Pdeathsig: syscall.SIGKILL}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	end := func() {
		_ = cmd.Process.Kill() //nolint:errcheck // one that ended has nothing to kill
		_ = cmd.Wait()         //nolint:errcheck // killed
	}
	t.Cleanup(end)

	// THE JAIL, AND THEN THE WHOLE BASE IT WAS UNDER, TAKEN AWAY.
	j := jail{base: fresh.cfg.ChrootBase, execName: filepath.Base(execDir), id: id}
	if err := os.MkdirAll(j.dir(), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(fresh.cfg.ChrootBase); err != nil {
		t.Fatal(err)
	}

	if procs, err := os.ReadFile(filepath.Join(cgroup, "cgroup.procs")); err != nil || len(procs) != 0 {
		t.Fatalf("the instance's own cgroup.procs = %q, %v; the test wants its process beneath it", procs, err)
	}

	if _, found, err := fresh.Find(t.Context(), id); found || !errors.Is(err, ErrVMMWithoutJail) {
		t.Fatalf("Find of a running process whose jail is gone = %t, %v", found, err)
	}

	if teardown, err := fresh.Destroy(t.Context(), id); teardown == provider.TeardownStopped ||
		!errors.Is(err, ErrVMMWithoutJail) {
		t.Fatalf("Destroy of a running process whose jail is gone = %v, %v", teardown, err)
	}

	end()

	// ITS CGROUP SAYS SO A MOMENT AFTER THE PROCESS IS REAPED.
	for deadline := time.Now().Add(cgroupReleaseWait); ; time.Sleep(cgroupReleasePoll) {
		_, found, err := fresh.Find(t.Context(), id)
		if err == nil && !found {
			break
		}

		if found || !errors.Is(err, ErrVMMWithoutJail) || time.Now().After(deadline) {
			t.Fatalf("Find of a process that ended = %t, %v", found, err)
		}
	}
}
