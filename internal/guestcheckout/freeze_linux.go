//go:build linux

package guestcheckout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// CgroupFreezer freezes and thaws a guest's applications through cgroup v2's freezer, for a
// suspension's barrier (#514): every cgroup but those KeptCgroups names, so a frozen process
// runs no instruction and writes nothing until it is thawed, and a restored suspension's
// applications run nothing before their clock, their home and their agent are back.
//
// ITS OWN FREEZE ALONE IS LET GO: Freeze names each cgroup to its caller before it freezes
// it, the caller's journal owns it by path and inode, and Thaw writes only to a cgroup whose
// directory is still that inode. One something else froze before it is never adopted.
type CgroupFreezer struct {
	// Root is the cgroup2 mount; empty is /sys/fs/cgroup.
	Root string
	// Kept are the cgroups left running, by path beneath Root; nil is KeptCgroups.
	Kept []string
	// events reads a cgroup's events file, the kernel's unless a test says otherwise.
	events func(dir string) ([]byte, error)
	// kernelThread says a pid in the root cgroup is a kernel thread, which no freezer holds.
	kernelThread func(pid int) (bool, error)
}

var _ Freezer = (*CgroupFreezer)(nil)

// KeptCgroups are the cgroups a suspension leaves running, in one place (#514): the
// system's own (init, the journal, the device manager, the bus, the login manager, the
// network, its resolver and its clock), which the barrier's services need and which hold
// nothing of the owner's; and of billet's, only the two the barrier runs through: the
// checkout service, which answers the suspend and the wake, and the secrets receiver,
// which mounts the home a wake is given. EVERY OTHER CGROUP IS FROZEN: a terminal's shell
// runs in its attach unit's cgroup, the owner's containers in their own scopes, and
// anything the owner starts from either would run on behind the barrier.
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
}

// freezePoll is how often a freeze or a thaw is read back.
const freezePoll = 50 * time.Millisecond

// maxFreezePasses bounds how often the cgroups are listed again for ones that appeared
// since the last pass: a guest starting units without end never lets a freeze settle.
const maxFreezePasses = 20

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
func (f *CgroupFreezer) keptHere(path string) (kept, above bool) {
	for _, k := range f.kept() {
		if k == path {
			return true, false
		}

		if path == "" || strings.HasPrefix(k, path+"/") {
			above = true
		}
	}

	return false, above
}

// children lists dir's child cgroups by path beneath the root.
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

// targets are the cgroups a suspension freezes: every child of the root, and of every
// slice holding a kept cgroup, that is neither kept nor such a slice.
func (f *CgroupFreezer) targets(path string) ([]string, error) {
	children, err := f.children(path)
	if err != nil {
		return nil, err
	}

	var out []string

	for _, c := range children {
		switch kept, above := f.keptHere(c); {
		case kept:
		case above:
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

// Freeze freezes every target owned does not name, naming each to own before it is frozen,
// lists again until a pass freezes nothing more, waits until every owned cgroup reads
// frozen, and then proves every populated cgroup outside what is kept reads frozen.
func (f *CgroupFreezer) Freeze(ctx context.Context, owned []Cgroup, own func(Cgroup) error) error {
	owned = slices.Clone(owned)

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
			if slices.ContainsFunc(owned, func(cg Cgroup) bool { return cg.Path == path }) {
				continue
			}

			cg, ok, err := f.freezeOne(path, own)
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

	return f.verify("")
}

// freezeOne freezes the cgroup at path, naming it to own first, and answers it; false for
// one gone since the listing or frozen already by something else, which is never owned.
func (f *CgroupFreezer) freezeOne(path string, own func(Cgroup) error) (Cgroup, bool, error) {
	dir := filepath.Join(f.root(), path)

	inode, err := inodeOf(dir)
	if errors.Is(err, os.ErrNotExist) {
		return Cgroup{}, false, nil
	} else if err != nil {
		return Cgroup{}, false, err
	}

	held, err := os.ReadFile(filepath.Join(dir, "cgroup.freeze"))

	switch {
	case errors.Is(err, os.ErrNotExist):
		return Cgroup{}, false, nil
	case err != nil:
		return Cgroup{}, false, fmt.Errorf("guestcheckout: read %s's freezer: %w", path, err)
	case bytes.Equal(bytes.TrimSpace(held), []byte("1")):
		// ANOTHER'S FREEZE, which verify still requires to read frozen.
		return Cgroup{}, false, nil
	}

	cg := Cgroup{Path: path, Inode: inode}

	// OWNED BEFORE IT IS WRITTEN, so a write that took and answered an error is still let go.
	if err := own(cg); err != nil {
		return Cgroup{}, false, err
	}

	if err := os.WriteFile(filepath.Join(dir, "cgroup.freeze"), []byte("1"), 0); err != nil &&
		!errors.Is(err, os.ErrNotExist) {
		return Cgroup{}, false, fmt.Errorf("guestcheckout: freeze %s: %w", path, err)
	}

	return cg, true, nil
}

// verify proves every populated cgroup at or under path is kept, reads frozen, or is a slice
// holding a kept one with no process of its own (a kernel thread alone in the root).
func (f *CgroupFreezer) verify(path string) error {
	kept, above := f.keptHere(path)
	if kept {
		return nil
	}

	if path != "" {
		events, err := f.readEvents(filepath.Join(f.root(), path))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}

		switch {
		case hasLine(events, []byte("frozen 1")):
			return nil
		case !above && hasLine(events, []byte("populated 0")):
			return nil
		case !above:
			return fmt.Errorf("guestcheckout: %s runs and is neither kept nor frozen", path)
		}
	}

	// A SLICE DESCENDED INTO HOLDS NO PROCESS OF ITS OWN, the root none but kernel threads.
	if err := f.noProcesses(path); err != nil {
		return err
	}

	children, err := f.children(path)
	if err != nil {
		return err
	}

	for _, c := range children {
		if err := f.verify(c); err != nil {
			return err
		}
	}

	return nil
}

// noProcesses refuses a slice with a process directly in it: in the root, one that is not a
// kernel thread.
func (f *CgroupFreezer) noProcesses(path string) error {
	raw, err := os.ReadFile(filepath.Join(f.root(), path, "cgroup.procs"))
	if err != nil {
		return fmt.Errorf("guestcheckout: read the processes in %q: %w", path, err)
	}

	for field := range strings.FieldsSeq(string(raw)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			return fmt.Errorf("guestcheckout: %q lists a process that is not a pid", path)
		}

		if path == "" {
			kthread, err := f.isKernelThread(pid)
			if err != nil {
				return err
			}

			if kthread {
				continue
			}
		}

		return fmt.Errorf("guestcheckout: process %d runs directly in %q, which nothing freezes", pid, path)
	}

	return nil
}

// Thaw lets go of cg while its directory is still its inode, and waits until it reads
// thawed. A cgroup gone, or replaced under its path, is nothing to let go of.
func (f *CgroupFreezer) Thaw(ctx context.Context, cg Cgroup) error {
	if !cgroupPath(cg.Path) {
		return fmt.Errorf("guestcheckout: %q is not a cgroup's path", cg.Path)
	}

	dir := filepath.Join(f.root(), cg.Path)

	inode, err := inodeOf(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}

	if inode != cg.Inode {
		return nil
	}

	if err := os.WriteFile(filepath.Join(dir, "cgroup.freeze"), []byte("0"), 0); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return fmt.Errorf("guestcheckout: thaw %s: %w", cg.Path, err)
	}

	return f.await(ctx, []Cgroup{cg}, "frozen 0")
}

// await waits, within ctx, until every cgroup reads want in its events, or is gone or
// replaced.
func (f *CgroupFreezer) await(ctx context.Context, cgroups []Cgroup, want string) error {
	poll := time.NewTicker(freezePoll)
	defer poll.Stop()

	for _, cg := range cgroups {
		dir := filepath.Join(f.root(), cg.Path)

		for {
			inode, err := inodeOf(dir)
			if errors.Is(err, os.ErrNotExist) || (err == nil && inode != cg.Inode) {
				break
			}

			if err != nil {
				return err
			}

			events, err := f.readEvents(dir)
			if errors.Is(err, os.ErrNotExist) {
				break
			}

			if err != nil {
				return err
			}

			if hasLine(events, []byte(want)) {
				break
			}

			select {
			case <-ctx.Done():
				return fmt.Errorf("guestcheckout: %s did not read %s within its bound: %w", cg.Path, want, ctx.Err())
			case <-poll.C:
			}
		}
	}

	return nil
}

func (f *CgroupFreezer) readEvents(dir string) ([]byte, error) {
	if f.events != nil {
		return f.events(dir)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "cgroup.events"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("guestcheckout: read %s's events: %w", dir, err)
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

// kernelThread says pid is a kernel thread, from its stat's flags. A process gone is none.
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

// inodeOf is dir's inode, not following a link.
func inodeOf(dir string) (uint64, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return 0, err
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() {
		return 0, fmt.Errorf("guestcheckout: %s is not a cgroup's directory", dir)
	}

	return st.Ino, nil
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
