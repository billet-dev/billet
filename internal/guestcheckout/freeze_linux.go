//go:build linux

package guestcheckout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// CgroupFreezer freezes and thaws a guest's applications through cgroup v2's freezer, for a
// suspension's barrier (#514): every cgroup but those KeptCgroups names, so a frozen process
// runs no instruction and writes nothing until it is thawed, and a restored suspension's
// applications run nothing before their clock, their home and their agent are back.
//
// ITS OWN FREEZE ALONE IS LET GO: Freeze names each cgroup to its caller before it freezes
// it, the caller's journal owns it by path and inode, and every write is made through a
// descriptor of the directory whose inode was owned, so a unit that replaced it under the
// same name is never frozen for it nor thawed. One something else froze before it is never
// adopted.
type CgroupFreezer struct {
	// Root is the cgroup2 mount; empty is /sys/fs/cgroup.
	Root string
	// Kept are the cgroups left running, by path beneath Root; nil is KeptCgroups.
	Kept []string
	// events reads a cgroup's events through its directory's descriptor, the kernel's unless a
	// test says otherwise.
	events func(dir int) ([]byte, error)
	// kernelThread says a pid in the root cgroup is a kernel thread, which no freezer holds.
	kernelThread func(pid int) (bool, error)
	// helperWait is how long a process in the root that is not a kernel thread is given to
	// end (a usermode helper the kernel runs there), helperWait/10 at a time.
	helperWait time.Duration
}

var _ Freezer = (*CgroupFreezer)(nil)

// KeptCgroups are the cgroups a suspension leaves running, in one place (#514): the
// system's own (init, the journal, the device manager, the bus, the login manager, the
// network, its resolver and its clock), which the barrier's services need and which hold
// nothing of the owner's; and of billet's, only three: the two the barrier runs through, the
// checkout service, which answers the suspend and the wake, and the secrets receiver, which
// mounts the home a wake is given; and the home's flusher (#1158), whose flush under way must
// end for the home to be let go of, and which begins none while the barrier holds the guest. EVERY OTHER CGROUP IS FROZEN, a kept one's children
// among them: a terminal's shell runs in its attach unit's cgroup, the owner's containers in
// their own scopes, and anything the owner starts from either would run on behind the
// barrier.
var KeptCgroups = []string{
	"init.scope",
	"system.slice/systemd-journald.service",
	"system.slice/systemd-udevd.service",
	"system.slice/dbus.service",
	"system.slice/systemd-logind.service",
	"system.slice/systemd-networkd.service",
	"system.slice/systemd-resolved.service",
	"system.slice/systemd-timesyncd.service",
	"system.slice/billet-guest-checkout.service",
	"system.slice/billet-guest-secrets.service",
	"system.slice/billet-guest-home-flush.service",
}

// freezePoll is how often a freeze or a thaw is read back.
const freezePoll = 50 * time.Millisecond

// maxFreezePasses bounds how often the cgroups are listed again for ones that appeared
// since the last pass: a guest starting units without end never lets a freeze settle.
const maxFreezePasses = 20

// defaultHelperWait is how long a usermode helper in the root cgroup is given to end.
const defaultHelperWait = time.Second

func (f *CgroupFreezer) root() string {
	if f.Root == "" {
		return "/sys/fs/cgroup"
	}

	return f.Root
}

func (f *CgroupFreezer) kept() []string {
	if f.Kept == nil {
		return KeptCgroups
	}

	return f.Kept
}

// keptHere says path is kept, and above says it is an ancestor of one that is: a slice
// descended into rather than frozen whole.
func (f *CgroupFreezer) keptHere(path string) (bool, bool) {
	var kept, above bool

	for _, k := range f.kept() {
		if k == path {
			kept = true
		}

		if path == "" || strings.HasPrefix(k, path+"/") {
			above = true
		}
	}

	return kept, above
}

// children lists the child cgroups at path by path beneath the root.
func (f *CgroupFreezer) children(path string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(f.root(), path))
	if err != nil {
		return nil, fmt.Errorf("guestcheckout: list the cgroups under %q: %w", path, err)
	}

	var out []string

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}

		if path == "" {
			out = append(out, e.Name())
		} else {
			out = append(out, path+"/"+e.Name())
		}
	}

	return out, nil
}

// targets are the cgroups a suspension freezes: every child of the root, of every slice
// holding a kept cgroup and of every kept cgroup, that is neither kept nor such a slice.
func (f *CgroupFreezer) targets(path string) ([]string, error) {
	children, err := f.children(path)
	if err != nil {
		return nil, err
	}

	var out []string

	for _, c := range children {
		switch kept, above := f.keptHere(c); {
		case kept, above:
			// A KEPT CGROUP RUNS, ITS CHILDREN DO NOT: anything it delegated is frozen.
			below, err := f.targets(c)
			if err != nil {
				return nil, err
			}

			out = append(out, below...)
		default:
			out = append(out, c)
		}
	}

	return out, nil
}

// cgroupDir is one cgroup's directory held open, by the inode it was opened as.
type cgroupDir struct {
	fd    int
	inode uint64
}

// openCgroup opens the cgroup at path, following no link: gone is os.ErrNotExist.
func (f *CgroupFreezer) openCgroup(path string) (cgroupDir, error) {
	fd, err := unix.Open(filepath.Join(f.root(), path), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC,
		0)
	if errors.Is(err, unix.ENOENT) {
		return cgroupDir{}, os.ErrNotExist
	} else if err != nil {
		return cgroupDir{}, fmt.Errorf("guestcheckout: open the cgroup %s: %w", path, err)
	}

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)

		return cgroupDir{}, fmt.Errorf("guestcheckout: stat the cgroup %s: %w", path, err)
	}

	return cgroupDir{fd: fd, inode: st.Ino}, nil
}

func (d cgroupDir) close() { _ = unix.Close(d.fd) }

// readAt reads a cgroup file through the directory's descriptor: a cgroup removed since is
// os.ErrNotExist.
func readAt(dir int, name string) ([]byte, error) {
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENODEV) {
		return nil, os.ErrNotExist
	} else if err != nil {
		return nil, err
	}

	file := os.NewFile(uintptr(fd), name)
	defer func() { _ = file.Close() }()

	raw, err := io.ReadAll(io.LimitReader(file, 4096))
	if errors.Is(err, unix.ENODEV) || errors.Is(err, unix.ENOENT) {
		return nil, os.ErrNotExist
	}

	return raw, err
}

// writeAt writes a cgroup file through the directory's descriptor: a cgroup removed since is
// os.ErrNotExist.
func writeAt(dir int, name, value string) error {
	fd, err := unix.Openat(dir, name, unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENODEV) {
		return os.ErrNotExist
	} else if err != nil {
		return err
	}

	file := os.NewFile(uintptr(fd), name)

	_, werr := file.WriteString(value)
	cerr := file.Close()

	if errors.Is(werr, unix.ENODEV) || errors.Is(werr, unix.ENOENT) {
		return os.ErrNotExist
	}

	return errors.Join(werr, cerr)
}

// Freeze freezes every target owned does not name as the directory it is, naming each to own
// before it is frozen, writes the freeze again to each owned cgroup still the directory it
// owned (its earlier write may never have been made), lists again until a pass freezes
// nothing new, waits until every owned cgroup reads frozen, and then proves every populated
// cgroup outside what is kept reads frozen.
func (f *CgroupFreezer) Freeze(ctx context.Context, owned []Cgroup, own func(Cgroup) error) error {
	owned = slices.Clone(owned)

	// OWNED BEFORE THIS RUN: an intent a restart may have recorded and never carried out.
	for _, cg := range owned {
		if err := ctx.Err(); err != nil {
			return err
		}

		if err := f.refreeze(cg); err != nil {
			return err
		}
	}

	for pass := 0; ; pass++ {
		if pass == maxFreezePasses {
			return fmt.Errorf("guestcheckout: new cgroups kept appearing through %d passes of the freeze",
				maxFreezePasses)
		}

		targets, err := f.targets("")
		if err != nil {
			return err
		}

		froze := false

		for _, path := range targets {
			if err := ctx.Err(); err != nil {
				return err
			}

			cg, ok, err := f.freezeOne(path, owned, own)
			if err != nil {
				return err
			}

			if ok {
				owned, froze = append(owned, cg), true
			}
		}

		if !froze {
			break
		}
	}

	if err := f.await(ctx, owned, "frozen 1"); err != nil {
		return err
	}

	return f.verify(ctx)
}

// refreeze writes the freeze to an owned cgroup again, while it is the directory it owned;
// one gone or replaced is left as it is.
func (f *CgroupFreezer) refreeze(cg Cgroup) error {
	if !cgroupPath(cg.Path) {
		return fmt.Errorf("guestcheckout: %q is not a cgroup's path", cg.Path)
	}

	d, err := f.openCgroup(cg.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	defer d.close()

	if d.inode != cg.Inode {
		return nil
	}

	if err := writeAt(d.fd, "cgroup.freeze", "1"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("guestcheckout: freeze %s again: %w", cg.Path, err)
	}

	return nil
}

// freezeOne freezes the cgroup at path, naming it to own first, through the descriptor of
// the directory it named, and answers it; false for one owned already as this directory,
// gone since the listing, or frozen already by something else, which is never owned.
func (f *CgroupFreezer) freezeOne(path string, owned []Cgroup, own func(Cgroup) error) (Cgroup, bool, error) {
	d, err := f.openCgroup(path)
	if errors.Is(err, os.ErrNotExist) {
		return Cgroup{}, false, nil
	} else if err != nil {
		return Cgroup{}, false, err
	}
	defer d.close()

	cg := Cgroup{Path: path, Inode: d.inode}

	if slices.Contains(owned, cg) {
		return Cgroup{}, false, nil
	}

	held, err := readAt(d.fd, "cgroup.freeze")

	switch {
	case errors.Is(err, os.ErrNotExist):
		return Cgroup{}, false, nil
	case err != nil:
		return Cgroup{}, false, fmt.Errorf("guestcheckout: read %s's freezer: %w", path, err)
	case bytes.Equal(bytes.TrimSpace(held), []byte("1")):
		// ANOTHER'S FREEZE, which verify still requires to read frozen.
		return Cgroup{}, false, nil
	}

	// OWNED BEFORE IT IS WRITTEN, so a write that took and answered an error is still let go.
	if err := own(cg); err != nil {
		return Cgroup{}, false, err
	}

	if err := writeAt(d.fd, "cgroup.freeze", "1"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return Cgroup{}, false, fmt.Errorf("guestcheckout: freeze %s: %w", path, err)
	}

	return cg, true, nil
}

// verify proves every populated cgroup outside what is kept reads frozen: a kept one's own
// processes run, and so do kernel threads in the root, but a slice descended into holds no
// process of its own, and a process in the root that is not a kernel thread is waited out
// as a usermode helper the kernel runs there, and refuses the freeze if it stays.
func (f *CgroupFreezer) verify(ctx context.Context) error {
	if err := f.verifyAt(ctx, ""); err != nil {
		return err
	}

	return f.rootHelpersEnd(ctx)
}

func (f *CgroupFreezer) verifyAt(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	kept, above := f.keptHere(path)

	if path != "" && !kept {
		d, err := f.openCgroup(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}

		events, err := f.readEvents(d.fd)

		d.close()

		switch {
		case errors.Is(err, os.ErrNotExist):
			// THE DIRECTORY OPENED, SO IT WAS THERE: events gone means it went since.
			if _, statErr := os.Lstat(filepath.Join(f.root(), path)); !errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("guestcheckout: %s's events could not be read, so whether it runs could not be "+
					"told", path)
			}

			return nil
		case err != nil:
			return err
		case hasLine(events, []byte("frozen 1")):
			return nil
		case !above:
			// EMPTY OR NOT: every cgroup the passes saw was frozen, and an empty one reads frozen
			// at once, so one that does not was made since, for a process about to run in it.
			return fmt.Errorf("guestcheckout: %s is neither kept nor frozen", path)
		}
	}

	// A SLICE DESCENDED INTO HOLDS NO PROCESS OF ITS OWN; THE ROOT'S ARE ASKED APART.
	if path != "" && !kept {
		if err := f.noProcesses(path); err != nil {
			return err
		}
	}

	children, err := f.children(path)
	if err != nil {
		return err
	}

	for _, c := range children {
		if err := f.verifyAt(ctx, c); err != nil {
			return err
		}
	}

	return nil
}

// noProcesses refuses a slice with a process directly in it.
func (f *CgroupFreezer) noProcesses(path string) error {
	pids, err := f.procs(path)
	if err != nil {
		return err
	}

	if len(pids) > 0 {
		return fmt.Errorf("guestcheckout: process %d runs directly in %q, which nothing freezes", pids[0], path)
	}

	return nil
}

// rootHelpersEnd refuses a process in the root cgroup that is not a kernel thread and does
// not end within the helper's wait: a usermode helper the kernel started there ends at once.
func (f *CgroupFreezer) rootHelpersEnd(ctx context.Context) error {
	wait := f.helperWait
	if wait <= 0 {
		wait = defaultHelperWait
	}

	deadline := time.Now().Add(wait)

	for {
		left, err := f.rootProcesses()
		if err != nil || len(left) == 0 {
			return err
		}

		if !time.Now().Before(deadline) {
			return fmt.Errorf("guestcheckout: process %d runs directly in the root cgroup, which nothing freezes",
				left[0])
		}

		poll := time.NewTimer(wait / 10)

		select {
		case <-ctx.Done():
			poll.Stop()

			return fmt.Errorf("guestcheckout: process %d runs directly in the root cgroup: %w", left[0], ctx.Err())
		case <-poll.C:
		}
	}
}

// rootProcesses are the processes in the root cgroup that are not kernel threads.
func (f *CgroupFreezer) rootProcesses() ([]int, error) {
	pids, err := f.procs("")
	if err != nil {
		return nil, err
	}

	var left []int

	for _, pid := range pids {
		kthread, err := f.isKernelThread(pid)
		if err != nil {
			return nil, err
		}

		if !kthread {
			left = append(left, pid)
		}
	}

	return left, nil
}

// procs are the pids cgroup.procs at path lists.
func (f *CgroupFreezer) procs(path string) ([]int, error) {
	raw, err := os.ReadFile(filepath.Join(f.root(), path, "cgroup.procs"))
	if err != nil {
		return nil, fmt.Errorf("guestcheckout: read the processes in %q: %w", path, err)
	}

	var pids []int

	for field := range strings.FieldsSeq(string(raw)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			return nil, fmt.Errorf("guestcheckout: %q lists a process that is not a pid", path)
		}

		pids = append(pids, pid)
	}

	return pids, nil
}

// Thaw lets go of cg through a descriptor of its directory, only while that directory is its
// inode, and waits until it reads thawed. A cgroup gone, or replaced under its path, is
// nothing to let go of.
func (f *CgroupFreezer) Thaw(ctx context.Context, cg Cgroup) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if !cgroupPath(cg.Path) {
		return fmt.Errorf("guestcheckout: %q is not a cgroup's path", cg.Path)
	}

	d, err := f.openCgroup(cg.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	defer d.close()

	if d.inode != cg.Inode {
		return nil
	}

	if err := writeAt(d.fd, "cgroup.freeze", "0"); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return fmt.Errorf("guestcheckout: thaw %s: %w", cg.Path, err)
	}

	return f.awaitDir(ctx, d, cg.Path, "frozen 0")
}

// await waits, within ctx, until every owned cgroup still the directory it owned reads want
// in its events.
func (f *CgroupFreezer) await(ctx context.Context, cgroups []Cgroup, want string) error {
	for _, cg := range cgroups {
		d, err := f.openCgroup(cg.Path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}

		if d.inode != cg.Inode {
			d.close()

			continue
		}

		err = f.awaitDir(ctx, d, cg.Path, want)

		d.close()

		if err != nil {
			return err
		}
	}

	return nil
}

// awaitDir waits, within ctx, until the cgroup d holds open reads want, or is removed.
func (f *CgroupFreezer) awaitDir(ctx context.Context, d cgroupDir, path, want string) error {
	poll := time.NewTicker(freezePoll)
	defer poll.Stop()

	for {
		events, err := f.readEvents(d.fd)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		if err != nil {
			return err
		}

		if hasLine(events, []byte(want)) {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("guestcheckout: %s did not read %s within its bound: %w", path, want, ctx.Err())
		case <-poll.C:
		}
	}
}

func (f *CgroupFreezer) readEvents(dir int) ([]byte, error) {
	if f.events != nil {
		return f.events(dir)
	}

	raw, err := readAt(dir, "cgroup.events")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("guestcheckout: read a cgroup's events: %w", err)
	}

	return raw, err
}

func (f *CgroupFreezer) isKernelThread(pid int) (bool, error) {
	if f.kernelThread != nil {
		return f.kernelThread(pid)
	}

	return kernelThread(pid)
}

// pfKthread is the kernel's flag of a kernel thread in /proc/<pid>/stat.
const pfKthread = 0x00200000

// kernelThread says pid is a kernel thread, from its stat's flags. A process gone is none
// that runs, and is answered as one.
func kernelThread(pid int) (bool, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return true, nil
	} else if err != nil {
		return false, fmt.Errorf("guestcheckout: read process %d's stat: %w", pid, err)
	}

	flags, err := statField(raw, 9)
	if err != nil {
		return false, fmt.Errorf("guestcheckout: process %d's stat: %w", pid, err)
	}

	v, err := strconv.ParseUint(flags, 10, 64)
	if err != nil {
		return false, fmt.Errorf("guestcheckout: process %d's stat names no flags", pid)
	}

	return v&pfKthread != 0, nil
}

// statField is the n'th field (from 1) of a /proc/<pid>/stat line, read past the command's
// name, which is in parentheses and may hold spaces.
func statField(raw []byte, n int) (string, error) {
	end := bytes.LastIndexByte(raw, ')')
	if end < 0 || n < 3 {
		return "", errors.New("not a stat line")
	}

	fields := strings.Fields(string(raw[end+1:]))
	if len(fields) < n-2 {
		return "", errors.New("a stat line too short")
	}

	return fields[n-3], nil
}

// hasLine says events holds line as one of its lines.
func hasLine(events, line []byte) bool {
	for l := range bytes.SplitSeq(events, []byte("\n")) {
		if bytes.Equal(bytes.TrimSpace(l), line) {
			return true
		}
	}

	return false
}
