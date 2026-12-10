//go:build linux

package firecracker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

	if err := p.makeScratch(t.Context(), s, size, keepScratch(&s)); err != nil {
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

// A SCRATCH IS MOUNTED INSIDE ANOTHER PROCESS'S OWN MOUNT NAMESPACE, AND NOWHERE ELSE (#514): the
// production mountInVMM, from a thread that joined that namespace, mounts it there owned by the
// account asked, the host's own mount table never naming it; unmountInVMM takes it away, and asked
// again finds nothing to take; and statfsFree reads what statfs says.
//
// Opt-in as TestARealScratchIsMadeAndRemovedAsTheFakesSay is, its process of another namespace
// `unshare --mount` running `sleep`.
func TestARealScratchIsMountedInsideAnotherNamespace(t *testing.T) {
	if os.Getenv("BILLET_REAL_SCRATCH") != "1" {
		t.Skip("set BILLET_REAL_SCRATCH=1, as root with dm_crypt loaded, to make a real scratch")
	}

	p := &Provider{
		scratchDir: t.TempDir(), sysBlock: "/sys/block", mapperDir: "/dev/mapper", dmCrypt: dmCryptModule,
		run: execRunner, runInput: execRunnerInput, lookPath: exec.LookPath, bootWait: time.Minute,
	}

	instance := "billet-0e0e0e0e" + strings.Repeat("0", 20) + "514d"

	s, err := p.scratchFor(instance)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := p.removeScratch(context.WithoutCancel(t.Context()), s); err != nil {
			t.Errorf("the cleanup's removal of the scratch: %v", err)
		}
	})

	if err := p.makeScratch(t.Context(), s, 64<<20, keepScratch(&s)); err != nil {
		t.Fatalf("makeScratch: %v", err)
	}

	other := exec.CommandContext(t.Context(), "unshare", "--mount", "--propagation", "private", "sleep", "120")
	if err := other.Start(); err != nil {
		t.Fatalf("start a process of another mount namespace: %v", err)
	}

	// ITS END IS A KILL, which Wait answers as one: only that it ended is wanted.
	t.Cleanup(func() {
		if err := other.Process.Kill(); err != nil {
			t.Logf("kill the process of another namespace: %v", err)
		}

		if err := other.Wait(); err != nil {
			t.Logf("the process of another namespace ended: %v", err)
		}
	})

	// ITS OWN NAMESPACE, once unshare has made it and exec'd sleep.
	self, err := os.Readlink("/proc/self/ns/mnt")
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(10 * time.Second)

	for {
		ns, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/mnt", other.Process.Pid))
		if err == nil && ns != self {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("the process never had a mount namespace of its own: %v", err)
		}

		time.Sleep(50 * time.Millisecond)
	}

	// A TARGET THAT IS A LINK IS REFUSED, and nothing is mounted where it points.
	elsewhere := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")

	if err := os.Symlink(elsewhere, link); err != nil {
		t.Fatal(err)
	}

	if err := mountInVMM(other.Process.Pid, startedHere, p.scratchDevice(s), link, 65534, 65534); !errors.Is(err, unix.ELOOP) {
		t.Errorf("mountInVMM at a link = %v, want ELOOP", err)
	}

	if theirs, err := os.ReadFile(fmt.Sprintf("/proc/%d/mountinfo", other.Process.Pid)); err != nil ||
		strings.Contains(string(theirs), " "+elsewhere+" ") || strings.Contains(string(theirs), " "+link+" ") {
		t.Errorf("a mount at a link reached its namespace (%v)", err)
	}

	target := t.TempDir()

	// A PID ITS PROOF REFUSES ONCE PINNED IS NEVER JOINED (#1687), and nothing is mounted.
	refused := func(int) error { return errors.New("not the VMM asked of") }
	if err := mountInVMM(other.Process.Pid, refused, p.scratchDevice(s), target, 65534, 65534); err == nil ||
		!strings.Contains(err.Error(), "once pinned") {
		t.Errorf("mountInVMM of a pid its proof refuses = %v, want refused once pinned", err)
	}

	if theirs, err := os.ReadFile(fmt.Sprintf("/proc/%d/mountinfo", other.Process.Pid)); err != nil ||
		strings.Contains(string(theirs), " "+target+" ") {
		t.Errorf("a mount its proof refused reached its namespace (%v)", err)
	}

	if _, _, err := vmmRootOf(other.Process.Pid, refused); err == nil {
		t.Error("the view of a pid its proof refuses was opened")
	}

	if err := mountInVMM(other.Process.Pid, startedHere, p.scratchDevice(s), target, 65534, 65534); err != nil {
		t.Fatalf("mountInVMM: %v", err)
	}

	theirs, err := os.ReadFile(fmt.Sprintf("/proc/%d/mountinfo", other.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}

	ours, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(theirs), " "+target+" ") || strings.Contains(string(ours), " "+target+" ") {
		t.Errorf("the scratch is mounted in its namespace %t and in the host's %t, want only the first",
			strings.Contains(string(theirs), " "+target+" "), strings.Contains(string(ours), " "+target+" "))
	}

	// PROVED THE SCRATCH AS THAT NAMESPACE SEES IT, through the view its pidfd pinned (#1687), and
	// another directory proved not.
	view, done, err := vmmRootOf(other.Process.Pid, startedHere)
	if err != nil {
		t.Fatalf("vmmRootOf: %v", err)
	}
	defer done()

	if !strings.HasPrefix(view, "/proc/self/fd/") {
		t.Errorf("the view is %s, want a path through its own descriptor", view)
	}

	if err := scratchMountedIn(view, target, p.scratchDevice(s)); err != nil {
		t.Errorf("scratchMountedIn of the mounted scratch: %v", err)
	}

	if err := scratchMountedIn(view, t.TempDir(), p.scratchDevice(s)); err == nil ||
		!strings.Contains(err.Error(), "is not on the scratch's filesystem") {
		t.Errorf("scratchMountedIn of a directory that holds no scratch = %v, want it refused for that", err)
	}

	// AND THIS PROCESS NEVER LEFT ITS OWN NAMESPACE: the thread that joined that one came back.
	if after, err := os.Readlink("/proc/self/ns/mnt"); err != nil || after != self {
		t.Errorf("this process's mount namespace after the mount is %s (%v), want %s", after, err, self)
	}

	var st unix.Stat_t
	if err := unix.Stat(fmt.Sprintf("/proc/%d/root%s", other.Process.Pid, target), &st); err != nil ||
		st.Uid != 65534 || st.Gid != 65534 {
		t.Errorf("the scratch's root, seen in its namespace, is owned %d:%d (%v), want 65534:65534", st.Uid, st.Gid,
			err)
	}

	for i := range 2 {
		if err := unmountInVMM(other.Process.Pid, startedHere, target); err != nil {
			t.Errorf("unmountInVMM, asked %d times: %v", i+1, err)
		}
	}

	theirs, err = os.ReadFile(fmt.Sprintf("/proc/%d/mountinfo", other.Process.Pid))
	if err != nil || strings.Contains(string(theirs), " "+target+" ") {
		t.Errorf("the scratch is still mounted in its namespace after its unmount: %v", err)
	}

	free, dev, err := statfsFree(target)

	var fs unix.Statfs_t
	if statErr := unix.Statfs(target, &fs); err != nil || statErr != nil || free != fs.Bavail*uint64(fs.Bsize) {
		t.Errorf("statfsFree = %d (device %d), %v; statfs says %d, %v", free, dev, err, fs.Bavail*uint64(fs.Bsize),
			statErr)
	}
}

// A SCRATCH HOLDS ITS GUEST'S CAPTURE, ITS LARGEST GUEST'S TOO (#514): sized by scratchSize, the
// filesystem mkfs makes on it leaves room for a memory file as large as the guest and a state file
// as large as maxCapturedState, both allocated in full, where mkfs's default inode tables and
// resize reserve did not from a guest of about 13 GiB up.
//
// Opt-in (BILLET_REAL_SCRATCH=1), as TestARealScratchIsMadeAndRemovedAsTheFakesSay: its file is
// sparse, and only the filesystem's metadata is written to it. Measured passing on billet-testenv
// on 2026-12-06: 176, 174 and 169 MiB left for a 1, 16 and 64 GiB guest.
func TestARealScratchHoldsItsGuestsCapture(t *testing.T) {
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

	for i, memory := range []int64{1 << 30, 16 << 30, 64 << 30} {
		instance := fmt.Sprintf("billet-0e0e0e0e%020d514%d", 0, i)

		s, err := p.scratchFor(instance)
		if err != nil {
			t.Fatal(err)
		}

		func() {
			defer func() {
				if err := p.removeScratch(context.WithoutCancel(t.Context()), s); err != nil {
					t.Errorf("remove the scratch for %d GiB: %v", memory>>30, err)
				}
			}()

			if err := p.makeScratch(t.Context(), s, scratchSize(memory), keepScratch(&s)); err != nil {
				t.Fatalf("makeScratch for %d GiB: %v", memory>>30, err)
			}

			mnt := t.TempDir()
			if err := unix.Mount(p.scratchDevice(s), mnt, "ext4", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
				t.Fatalf("mount the scratch: %v", err)
			}

			defer func() {
				if err := unix.Unmount(mnt, 0); err != nil {
					t.Errorf("unmount the scratch: %v", err)
				}
			}()

			for name, size := range map[string]int64{suspendMemoryFile: memory, suspendStateFile: maxCapturedState} {
				f, err := os.OpenFile(filepath.Join(mnt, name), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
				if err != nil {
					t.Fatal(err)
				}

				allocErr := unix.Fallocate(int(f.Fd()), 0, 0, size)
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}

				if allocErr != nil {
					t.Errorf("a scratch for a %d GiB guest cannot hold its %s of %d bytes: %v", memory>>30, name, size,
						allocErr)
				}
			}

			free, _, err := statfsFree(mnt)
			if err != nil {
				t.Fatal(err)
			}

			t.Logf("measured: a scratch of %d bytes for a %d GiB guest has %d bytes free after its capture", scratchSize(memory),
				memory>>30, free)
		}()
	}
}

// A SCRATCH IS MOUNTED AT THE JAIL'S OWN PATH IN A PIVOT-ROOTED NAMESPACE (#514): the jailer
// pivot-roots its VMM into the jail and detaches the old root, so a thread that joins that
// namespace must resolve the scratch's mount point beneath the jail's root, as the VMM does, and
// the scratch is proved there through /proc/<pid>/root and seen at no path of the host's.
//
// Opt-in (BILLET_REAL_SCRATCH=1), as root with dm_crypt loaded and a static busybox at
// /usr/bin/busybox, which the pivot-rooted process runs from inside its new root.
func TestARealScratchIsMountedInsideAPivotRootedNamespace(t *testing.T) {
	if os.Getenv("BILLET_REAL_SCRATCH") != "1" {
		t.Skip("set BILLET_REAL_SCRATCH=1, as root with dm_crypt loaded, to make a real scratch")
	}

	p := &Provider{
		scratchDir: t.TempDir(), sysBlock: "/sys/block", mapperDir: "/dev/mapper", dmCrypt: dmCryptModule,
		run: execRunner, runInput: execRunnerInput, lookPath: exec.LookPath, bootWait: time.Minute,
	}

	instance := "billet-0e0e0e0e" + strings.Repeat("0", 20) + "514e"

	s, err := p.scratchFor(instance)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := p.removeScratch(context.WithoutCancel(t.Context()), s); err != nil {
			t.Errorf("the cleanup's removal of the scratch: %v", err)
		}
	})

	if err := p.makeScratch(t.Context(), s, 64<<20, keepScratch(&s)); err != nil {
		t.Fatalf("makeScratch: %v", err)
	}

	// A JAIL'S ROOT: its mount point, a static busybox, and the old root's place.
	jailRoot := t.TempDir()
	for _, dir := range []string{scratchMount, "old"} {
		if err := os.Mkdir(filepath.Join(jailRoot, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	busybox, err := os.ReadFile("/usr/bin/busybox")
	if err != nil {
		t.Fatalf("a static busybox to run inside the jail: %v", err)
	}

	if err := forkSafeWriteFile(filepath.Join(jailRoot, "busybox"), busybox, 0o755); err != nil {
		t.Fatal(err)
	}

	// AS THE JAILER DOES: its root a mount of its own, pivoted into, the old root detached.
	script := fmt.Sprintf("mount --bind %[1]s %[1]s && cd %[1]s && pivot_root . old && "+
		"exec ./busybox sh -c 'cd / && ./busybox umount -l /old && exec ./busybox sleep 120'", jailRoot)

	jailed := exec.CommandContext(t.Context(), "unshare", "--mount", "--propagation", "private", "sh", "-c", script)
	if err := jailed.Start(); err != nil {
		t.Fatalf("start a pivot-rooted process: %v", err)
	}

	t.Cleanup(func() {
		if err := jailed.Process.Kill(); err != nil {
			t.Logf("kill the pivot-rooted process: %v", err)
		}

		if err := jailed.Wait(); err != nil {
			t.Logf("the pivot-rooted process ended: %v", err)
		}
	})

	// PIVOTED ONCE ITS ROOT HOLDS NO old: the jailer's state before its VMM runs.
	view := fmt.Sprintf("/proc/%d/root", jailed.Process.Pid)
	deadline := time.Now().Add(10 * time.Second)

	for {
		_, busyErr := os.Stat(filepath.Join(view, "busybox"))
		entries, oldErr := os.ReadDir(filepath.Join(view, "old"))

		if busyErr == nil && oldErr == nil && len(entries) == 0 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("the process never pivoted into the jail's root: %v, %v", busyErr, oldErr)
		}

		time.Sleep(50 * time.Millisecond)
	}

	if err := mountInVMM(jailed.Process.Pid, startedHere, p.scratchDevice(s), "/"+scratchMount, 65534, 65534); err != nil {
		t.Fatalf("mountInVMM at the jail's /%s: %v", scratchMount, err)
	}

	// THROUGH THE VIEW ITS PIDFD PINNED (#1687), the pivoted root's.
	pinned, done, err := vmmRootOf(jailed.Process.Pid, startedHere)
	if err != nil {
		t.Fatalf("vmmRootOf of the pivot-rooted process: %v", err)
	}
	defer done()

	if err := scratchMountedIn(pinned, "/"+scratchMount, p.scratchDevice(s)); err != nil {
		t.Errorf("the scratch, as the pivot-rooted process sees it through its pinned view: %v", err)
	}

	if err := scratchMountedIn(view, "/"+scratchMount, p.scratchDevice(s)); err != nil {
		t.Errorf("the scratch, as the pivot-rooted process sees it: %v", err)
	}

	// NOT ON THE HOST, at the jail's directory or anywhere else.
	if err := scratchMountedIn("", filepath.Join(jailRoot, scratchMount), p.scratchDevice(s)); err == nil {
		t.Error("the scratch is mounted at the jail's directory as the host sees it")
	}

	ours, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(ours), scratchMount) {
		t.Error("the host's mountinfo names the scratch's mount point")
	}

	for i := range 2 {
		if err := unmountInVMM(jailed.Process.Pid, startedHere, "/"+scratchMount); err != nil {
			t.Errorf("unmountInVMM, asked %d times: %v", i+1, err)
		}
	}

	if err := scratchMountedIn(view, "/"+scratchMount, p.scratchDevice(s)); err == nil {
		t.Error("the scratch is still mounted in the pivot-rooted namespace after its unmount")
	}
}

// A RESUME'S SCRATCH IS MOUNTED ON THE HOST BEFORE THE JAILER, AND IS THE VMM'S (#514): mounted by
// descriptor at the jail's billet-resume, a process that then pivot-roots into the jail as the
// jailer does (every mount made a slave, the jail bound over itself recursively, MS_BIND|MS_REC,
// which carries the mount beneath it in; Firecracker's jailer/src/chroot.rs) sees it at
// /billet-resume on the scratch's device, its root the account's; once that process is gone the
// host unmounts it, and the scratch is removed.
//
// Opt-in (BILLET_REAL_SCRATCH=1), as TestARealScratchIsMountedInsideAPivotRootedNamespace.
func TestARealScratchOfAResumeIsMountedBeforeTheJailer(t *testing.T) {
	if os.Getenv("BILLET_REAL_SCRATCH") != "1" {
		t.Skip("set BILLET_REAL_SCRATCH=1, as root with dm_crypt loaded, to make a real scratch")
	}

	p := &Provider{
		scratchDir: t.TempDir(), sysBlock: "/sys/block", mapperDir: "/dev/mapper", dmCrypt: dmCryptModule,
		run: execRunner, runInput: execRunnerInput, lookPath: exec.LookPath, bootWait: time.Minute,
		unmountHost: unmountScratch,
	}

	instance := "billet-0e0e0e0e" + strings.Repeat("0", 20) + "514f"

	jailRoot := t.TempDir()

	s, err := p.scratchFor(instance)
	if err != nil {
		t.Fatal(err)
	}

	// THE RESUME'S NAMES, ITS MOUNT AT THIS JAIL ROOT.
	s.File = strings.TrimSuffix(s.File, ".img") + resumeScratchSuffix + ".img"
	s.Mapper += resumeScratchSuffix
	s.Mount = filepath.Join(jailRoot, resumeMount)

	removed := false

	t.Cleanup(func() {
		if !removed {
			if err := p.removeScratch(context.WithoutCancel(t.Context()), s); err != nil {
				t.Errorf("the cleanup's removal of the scratch: %v", err)
			}
		}
	})

	if err := p.makeScratch(t.Context(), s, 64<<20, keepScratch(&s)); err != nil {
		t.Fatalf("makeScratch: %v", err)
	}

	for _, dir := range []string{resumeMount, "old"} {
		if err := os.Mkdir(filepath.Join(jailRoot, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := mountResumeScratch(p.scratchDevice(s), s.Mount, 65534, 65534); err != nil {
		t.Fatalf("mountResumeScratch: %v", err)
	}

	if err := os.WriteFile(filepath.Join(s.Mount, resumeMemoryFile), []byte("the guest's memory"), 0o400); err != nil {
		t.Fatal(err)
	}

	busybox, err := os.ReadFile("/usr/bin/busybox")
	if err != nil {
		t.Fatalf("a static busybox to run inside the jail: %v", err)
	}

	if err := forkSafeWriteFile(filepath.Join(jailRoot, "busybox"), busybox, 0o755); err != nil {
		t.Fatal(err)
	}

	script := fmt.Sprintf("mount --make-rslave / && mount --rbind %[1]s %[1]s && cd %[1]s && pivot_root . old && "+
		"exec ./busybox sh -c 'cd / && ./busybox umount -l /old && exec ./busybox sleep 120'", jailRoot)

	jailed := exec.CommandContext(t.Context(), "unshare", "--mount", "--propagation", "private", "sh", "-c", script)
	if err := jailed.Start(); err != nil {
		t.Fatalf("start a pivot-rooted process: %v", err)
	}

	view := fmt.Sprintf("/proc/%d/root", jailed.Process.Pid)
	deadline := time.Now().Add(10 * time.Second)

	for {
		entries, oldErr := os.ReadDir(filepath.Join(view, "old"))
		if _, err := os.Stat(filepath.Join(view, "busybox")); err == nil && oldErr == nil && len(entries) == 0 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("the process never pivoted into the jail's root: %v", oldErr)
		}

		time.Sleep(50 * time.Millisecond)
	}

	// THE PROCESS SEES IT, AS THE VMM WOULD, ITS FILE READABLE THERE.
	if err := scratchMountedIn(view, "/"+resumeMount, p.scratchDevice(s)); err != nil {
		t.Errorf("the resume's scratch, as the pivot-rooted process sees it: %v", err)
	}

	if raw, err := os.ReadFile(filepath.Join(view, resumeMount, resumeMemoryFile)); err != nil ||
		string(raw) != "the guest's memory" {
		t.Errorf("the resume's memory file, as the process sees it = %q, %v", raw, err)
	}

	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(view, resumeMount), &st); err != nil || st.Uid != 65534 {
		t.Errorf("the resume's scratch root, seen in the process, is owned by %d (%v), want 65534", st.Uid, err)
	}

	// ONCE THE PROCESS IS GONE, the host unmounts it and the scratch goes.
	if err := jailed.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	if err := jailed.Wait(); err != nil {
		t.Logf("the pivot-rooted process ended: %v", err)
	}

	if err := p.removeScratch(t.Context(), s); err != nil {
		t.Fatalf("removeScratch of the resume's scratch, its process gone: %v", err)
	}

	removed = true

	if exists, err := p.mappingExists(s.Mapper); err != nil || exists {
		t.Errorf("the kernel's table after the removal names the mapping: %t, %v", exists, err)
	}
}

// startedHere is the proof of a process the test started itself, which is the "VMM" it asks of.
func startedHere(int) error { return nil }

// A VIEW OF A PROCESS THAT HAS ENDED IS NEVER OPENED (#1687), nor its namespace joined: its pid may
// already be another's.
func TestARealEndedProcessIsNeverPinned(t *testing.T) {
	if os.Getenv("BILLET_REAL_SCRATCH") != "1" {
		t.Skip("set BILLET_REAL_SCRATCH=1, as root, to pin a real process")
	}

	ended := exec.CommandContext(t.Context(), "true")
	if err := ended.Run(); err != nil {
		t.Fatal(err)
	}

	if _, _, err := vmmRootOf(ended.Process.Pid, startedHere); err == nil {
		t.Error("the view of a process that ended was opened")
	}

	if err := unmountInVMM(ended.Process.Pid, startedHere, "/billet-scratch"); err == nil {
		t.Error("the namespace of a process that ended was joined")
	}
}
