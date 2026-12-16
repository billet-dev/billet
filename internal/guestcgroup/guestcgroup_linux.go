//go:build linux

package guestcgroup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// controllers are the ones a launch is limited by.
const controllers = "+pids +memory"

// NewLimitedLeaf is the agent's, as root: a leaf name of its own under parent (where pids and
// memory are enabled), limited to pids tasks and memoryBytes of memory with no swap, each limit
// read back as written, for a process the agent starts beside the engine's subtree (its
// forwarder). Anything it cannot do removes the leaf and refuses.
func NewLimitedLeaf(parent, name string, pids int, memoryBytes int64) (string, error) {
	if err := validName(name); err != nil {
		return "", err
	}

	dir := filepath.Join(parent, name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", fmt.Errorf("guestcgroup: the leaf %s: %w", name, err)
	}

	for _, step := range []func() error{
		func() error { return limit(dir, "pids.max", strconv.Itoa(pids)) },
		func() error { return limit(dir, "memory.max", strconv.FormatInt(memoryBytes, 10)) },
		func() error { return swapOff(dir, "/proc/swaps") },
	} {
		if err := step(); err != nil {
			_ = os.Remove(dir)

			return "", fmt.Errorf("guestcgroup: limit the leaf %s: %w", name, err)
		}
	}

	return dir, nil
}

// Populated is whether the cgroup at dir holds a process, in it or below it, as its cgroup.events
// says, read strictly: could-not-tell is an error, never an empty cgroup.
func Populated(dir string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, "cgroup.events"))
	if err != nil {
		return false, err
	}

	return parsePopulated(string(data))
}

// Delegate is the agent's, as root: it makes the subtree name under the cgroup v2 mount, with
// pids and memory enabled down to every launch, the subtree's limits (the launches' and the
// engine's headroom together) and the launches' own set and root's, each read back as written,
// no swap for the subtree, and gives the engine (uid, gid) the subtree's cgroup.procs and the launches directory, nothing
// more. It answers the subtree's directory. Anything it cannot do is ErrNotDelegable, an
// existing subtree among them, so a session never starts without its limits; the controllers it
// enabled at the mount stay enabled after a refusal, which limits nothing.
//
// ROOT NEVER STARTS A PROCESS OF ITS OWN UNDER THE SUBTREE: cgroup v2 does not ask who owns a
// process it moves, so the engine could move it into a launch and kill it.
func Delegate(mount, name string, uid, gid int, lim Limits) (string, error) {
	if err := validName(name); err != nil {
		return "", errors.Join(ErrNotDelegable, err)
	}

	if lim.Pids <= 0 || lim.MemoryBytes <= 0 || lim.EnginePids <= 0 || lim.EngineMemoryBytes <= 0 {
		return "", fmt.Errorf("%w: limits %+v", ErrNotDelegable, lim)
	}

	// THE KERNEL KEEPS MEMORY IN PAGES and reads a limit back rounded down to one, so a limit
	// that is not a page multiple would be refused at its read-back; say why here instead.
	if page := int64(os.Getpagesize()); lim.MemoryBytes%page != 0 || lim.EngineMemoryBytes%page != 0 {
		return "", fmt.Errorf("%w: memory limits %+v are not multiples of the page size, %d", ErrNotDelegable, lim, page)
	}

	var fs unix.Statfs_t
	if err := unix.Statfs(mount, &fs); err != nil || fs.Type != unix.CGROUP2_SUPER_MAGIC {
		return "", fmt.Errorf("%w: %s is not a cgroup v2 mount", ErrNotDelegable, mount)
	}

	// THE CONTROLLERS AT THE MOUNT, which every level below can enable only if this one has.
	if err := enable(mount); err != nil {
		return "", err
	}

	dir := filepath.Join(mount, name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", fmt.Errorf("%w: %w", ErrNotDelegable, err)
	}

	engine, launches := filepath.Join(dir, EngineLeaf), filepath.Join(dir, Launches)

	steps := []func() error{
		func() error { return os.Mkdir(engine, 0o755) },
		func() error { return os.Mkdir(launches, 0o755) },
		func() error { return enable(dir) },
		func() error { return enable(launches) },
		// THE SUBTREE'S LIMITS, so nothing the engine starts outside a launch, and not the
		// engine either, runs unlimited.
		func() error { return limit(dir, "pids.max", strconv.Itoa(lim.Pids+lim.EnginePids)) },
		func() error {
			return limit(dir, "memory.max", strconv.FormatInt(lim.MemoryBytes+lim.EngineMemoryBytes, 10))
		},
		func() error { return limit(launches, "pids.max", strconv.Itoa(lim.Pids)) },
		func() error { return limit(launches, "memory.max", strconv.FormatInt(lim.MemoryBytes, 10)) },
		func() error { return swapOff(dir, "/proc/swaps") },
		// THE ENGINE'S, AND NOTHING MORE: the subtree's cgroup.procs, which cloning a child
		// from its leaf into a launch's needs (the common ancestor's), and the launches
		// directory it makes leaves in. Never a limit, a subtree_control, the subtree's
		// directory, its own leaf (which the agent starts it into) or the launches'
		// cgroup.procs.
		func() error { return os.Chown(filepath.Join(dir, "cgroup.procs"), uid, gid) },
		func() error { return os.Chown(launches, uid, gid) },
	}

	for _, step := range steps {
		if err := step(); err != nil {
			_ = os.Remove(engine)
			_ = os.Remove(launches)
			_ = os.Remove(dir)

			return "", fmt.Errorf("%w: %w", ErrNotDelegable, err)
		}
	}

	return dir, nil
}

// delegateMarker is the attribute systemd sets on the cgroup of a unit it delegated (measured
// 2026-12-16, systemd 255: trusted.delegate and user.delegate, each "1", on the unit's cgroup and
// not on its DelegateSubgroup=); only a process holding CAP_SYS_ADMIN sets a trusted one, so no
// process of the browser account can mark a cgroup delegated.
const delegateMarker = "trusted.delegate"

// Adopt is a Firecracker guest's engine's own, as root (#2156): where systemd started the engine
// with Delegate=yes and DelegateSubgroup=engine, a subtree below its unit's cgroup (AdoptedSubtree),
// laid out as Delegate lays one out, each limit read back as written, and the calling process moved
// into its engine leaf. It answers the subtree's directory;
// ErrNotDelegated where the engine's cgroup is in no subtree systemd delegated (an image whose
// unit asks for none, a container), which keeps the engine's sweep; and anything else, a
// delegation it found and could not take up or a cgroup it could not read, is ErrNotDelegable, so
// the engine serves no browser it cannot bound. selfCgroup is /proc/self/cgroup's text.
func Adopt(mount, selfCgroup string, lim Limits) (string, error) {
	path, err := parseSelfCgroup(selfCgroup)
	if err != nil {
		return "", errors.Join(ErrNotDelegable, err)
	}

	if path == "" {
		return "", ErrNotDelegated
	}

	var fs unix.Statfs_t
	if err := unix.Statfs(mount, &fs); err != nil {
		return "", fmt.Errorf("%w: %w", ErrNotDelegable, err)
	}

	if fs.Type != unix.CGROUP2_SUPER_MAGIC {
		return "", ErrNotDelegated
	}

	own := filepath.Join(mount, path)

	// THE ENGINE IN ITS UNIT'S OWN CGROUP, not its subgroup: a delegation there cannot be laid out
	// (no controller is enabled where a process is), so it is refused, never taken for none.
	if filepath.Base(own) != EngineLeaf || own == filepath.Join(mount, EngineLeaf) {
		switch marked, err := delegated(own); {
		case err != nil:
			return "", fmt.Errorf("%w: %w", ErrNotDelegable, err)
		case marked:
			return "", fmt.Errorf("%w: %s is delegated without the engine's own subgroup", ErrNotDelegable, own)
		default:
			return "", ErrNotDelegated
		}
	}

	dir := filepath.Dir(own)

	switch marked, err := delegated(dir); {
	case err != nil:
		return "", fmt.Errorf("%w: %w", ErrNotDelegable, err)
	case !marked:
		return "", ErrNotDelegated
	}

	// ITS LIMITS ARE JUDGED ONLY ONCE A DELEGATION IS FOUND: an engine with none keeps its sweep
	// whatever limits it could make.
	if lim.Pids <= 0 || lim.MemoryBytes <= 0 || lim.EnginePids <= 0 || lim.EngineMemoryBytes <= 0 {
		return "", fmt.Errorf("%w: limits %+v", ErrNotDelegable, lim)
	}

	if page := int64(os.Getpagesize()); lim.MemoryBytes%page != 0 || lim.EngineMemoryBytes%page != 0 {
		return "", fmt.Errorf("%w: memory limits %+v are not multiples of the page size, %d", ErrNotDelegable, lim, page)
	}

	// NO PROCESS IN THE UNIT'S OWN CGROUP, where the controllers are enabled for the subtree below.
	procs, err := os.ReadFile(filepath.Join(dir, "cgroup.procs")) //nolint:gosec // G703: the kernel's own path, absolute and clean, under the cgroup mount
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrNotDelegable, err)
	}

	if len(strings.Fields(string(procs))) != 0 {
		return "", fmt.Errorf("%w: %s holds processes beside the engine's leaf", ErrNotDelegable, dir)
	}

	// THE SUBTREE A LEVEL BELOW THE UNIT'S, laid out as Delegate lays one out (the engine's leaf
	// and the launches beside it, their limits pooled on the subtree as a MicroVM's are, the
	// launches' own besides, no swap), never on the unit's own cgroup: systemd puts a unit's own
	// limits back to its own at a daemon-reload or a set-property, and leaves the cgroups below it
	// and its subtree_control as they are (measured 2026-12-16, systemd 255: pids.max, memory.max
	// and memory.swap.max written on the unit read back as its defaults after either, and as
	// written below it). The unit's subtree_control, which delegation makes the engine's, alone is
	// written on it. The engine is moved into its leaf last, so a refusal leaves it where systemd
	// started it; what memory it touched before the move stays charged there, as cgroup v2 moves
	// no charge, which its first act keeps small.
	subtree := filepath.Join(dir, AdoptedSubtree)
	if err := os.Mkdir(subtree, 0o755); err != nil { //nolint:gosec // G703: the kernel's own path, absolute and clean, under the cgroup mount
		return "", fmt.Errorf("%w: %w", ErrNotDelegable, err)
	}

	engine, launches := filepath.Join(subtree, EngineLeaf), filepath.Join(subtree, Launches)

	steps := []func() error{
		func() error { return os.Mkdir(engine, 0o755) },   //nolint:gosec // G703: under the kernel's own path, absolute and clean, under the cgroup mount
		func() error { return os.Mkdir(launches, 0o755) }, //nolint:gosec // G703: under the kernel's own path, absolute and clean, under the cgroup mount
		func() error { return enable(dir) },
		func() error { return enable(subtree) },
		func() error { return enable(launches) },
		func() error { return limit(subtree, "pids.max", strconv.Itoa(lim.Pids+lim.EnginePids)) },
		func() error {
			return limit(subtree, "memory.max", strconv.FormatInt(lim.MemoryBytes+lim.EngineMemoryBytes, 10))
		},
		func() error { return limit(launches, "pids.max", strconv.Itoa(lim.Pids)) },
		func() error { return limit(launches, "memory.max", strconv.FormatInt(lim.MemoryBytes, 10)) },
		func() error { return swapOff(subtree, "/proc/swaps") },
		func() error { return write(filepath.Join(engine, "cgroup.procs"), strconv.Itoa(os.Getpid())) },
	}

	for _, step := range steps {
		if err := step(); err != nil {
			for _, d := range []string{engine, launches, subtree} {
				_ = os.Remove(d) //nolint:gosec // G703: what it made, under the cgroup mount
			}

			return "", fmt.Errorf("%w: %w", ErrNotDelegable, err)
		}
	}

	return subtree, nil
}

// delegated reads dir's delegateMarker three ways: "1" is delegated; absent, or on a filesystem
// that keeps no such attribute, is not; anything else is an error, never either.
func delegated(dir string) (bool, error) {
	buf := make([]byte, 8)

	n, err := unix.Getxattr(dir, delegateMarker, buf)

	switch {
	case errors.Is(err, unix.ENODATA), errors.Is(err, unix.EOPNOTSUPP):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read %s's %s: %w", dir, delegateMarker, err)
	case string(buf[:n]) != "1":
		return false, fmt.Errorf("%s's %s is not one systemd writes", dir, delegateMarker)
	}

	return true, nil
}

// vacateRounds bounds how often Vacate reads the mount's root again: a process there may fork
// while the others are moved, and its child is born where its parent was.
const vacateRounds = 10

// Vacate is the agent's, as root, before Delegate, where the mount's root is a cgroup namespace's
// root rather than the hierarchy's, as a Lambda MicroVM's is (measured 2026-12-09: the agent's
// processes in it, and enabling a controller there refused with EBUSY, the no-internal-process
// rule only the hierarchy's root is exempt from). It moves every process in the mount's root,
// whoever's, into the leaf name, made if absent, and answers only once the root holds none;
// anything else is ErrNotDelegable, naming what stayed, so a session is refused rather than run
// unlimited. The hierarchy's root, which has no cgroup.type, is left as it is. The leaf is never
// the subtree Delegate is asked for: a name of its own.
func Vacate(mount, name string) error {
	if err := validName(name); err != nil {
		return errors.Join(ErrNotDelegable, err)
	}

	var fs unix.Statfs_t
	if err := unix.Statfs(mount, &fs); err != nil || fs.Type != unix.CGROUP2_SUPER_MAGIC {
		return fmt.Errorf("%w: %s is not a cgroup v2 mount", ErrNotDelegable, mount)
	}

	_, err := os.Stat(filepath.Join(mount, "cgroup.type"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotDelegable, err)
	}

	leaf := filepath.Join(mount, name)
	if err := os.Mkdir(leaf, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%w: %w", ErrNotDelegable, err)
	}

	var pids []string

	// THE LAST ROUND'S MOVES ARE READ AGAIN: a root it emptied is answered empty.
	for round := 0; ; round++ {
		raw, err := os.ReadFile(filepath.Join(mount, "cgroup.procs"))
		if err != nil {
			return fmt.Errorf("%w: %w", ErrNotDelegable, err)
		}

		pids = strings.Fields(string(raw))
		if len(pids) == 0 {
			return nil
		}

		if round == vacateRounds {
			break
		}

		for _, field := range pids {
			// A PID AND NOTHING ELSE is written: the kernel's list is held to its shape. A 0 is a
			// process outside the reader's pid namespace, which the kernel would take as the
			// writer itself: one the agent cannot move, so it refuses at once.
			pid, err := strconv.Atoi(field)
			if err != nil || pid < 0 {
				return fmt.Errorf("%w: %s lists %q", ErrNotDelegable, mount, field)
			}

			if pid == 0 {
				return fmt.Errorf("%w: %s holds a process outside this pid namespace", ErrNotDelegable, mount)
			}

			// A PROCESS THAT ENDED meanwhile is no longer there to move.
			if err := write(filepath.Join(leaf, "cgroup.procs"), strconv.Itoa(pid)); err != nil && !errors.Is(err, unix.ESRCH) {
				return fmt.Errorf("%w: move %d out of %s: %w", ErrNotDelegable, pid, mount, err)
			}
		}
	}

	shown := pids
	if len(shown) > 16 {
		shown = shown[:16]
	}

	return fmt.Errorf("%w: %s still holds %d processes (%v) after %d rounds", ErrNotDelegable, mount, len(pids), shown, vacateRounds)
}

// limit writes a limit and reads it back as written: the kernel clamps a value past what it
// holds (a memory.max past its counter's range reads back max), and a limit it did not take
// as given is none.
func limit(dir, file, value string) error {
	path := filepath.Join(dir, file)
	if err := write(path, value); err != nil {
		return err
	}

	raw, err := os.ReadFile(path) //nolint:gosec // G703: a cgroup file under the mount and a validated name or the kernel's own path
	if err != nil {
		return err
	}

	if got := strings.TrimSpace(string(raw)); got != value {
		return fmt.Errorf("%s reads back %q, not %q", path, got, value)
	}

	return nil
}

// swapOff gives the subtree no swap, so its memory.max, and the launches', is the whole of what
// they hold. A kernel that accounts no swap has no memory.swap.max, and is admitted only on a
// host with no swap at all, as procSwaps says: swap it cannot charge is swap it cannot bound. A
// procSwaps it cannot read refuses too, as could-not-tell.
func swapOff(dir, procSwaps string) error {
	err := limit(dir, "memory.swap.max", "0")
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	raw, rerr := os.ReadFile(procSwaps)
	if rerr != nil {
		return fmt.Errorf("no swap accounting, and %s: %w", procSwaps, rerr)
	}

	return noSwap(string(raw))
}

// enable enables the launches' controllers in dir's subtree_control: the kernel refuses the
// write whole if any of them cannot be, so its error alone is the refusal.
func enable(dir string) error {
	control := filepath.Join(dir, "cgroup.subtree_control")

	if err := write(control, controllers); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrNotDelegable, control, err)
	}

	return nil
}

func write(path, value string) error {
	// THE AGENT'S OWN PATHS: its mount and a name validName admitted, and the cgroup files
	// beneath them.
	f, err := os.OpenFile(path, os.O_WRONLY|unix.O_NOFOLLOW, 0) //nolint:gosec // G703: the mount and a validated name
	if err != nil {
		return err
	}

	_, werr := f.WriteString(value)
	cerr := f.Close()

	return errors.Join(werr, cerr)
}

// Launch is one launch's leaf, the engine's: every process of the launch starts into it
// (CLONE_INTO_CGROUP through FD), and it is ended and removed whole.
type Launch struct {
	root *os.Root
	name string
	fd   *os.File
}

// NewLaunch makes the leaf name under the subtree's launches and opens it for a clone into it.
// Every path of the leaf is resolved beneath the launches directory, never through a link.
func NewLaunch(subtree, name string) (*Launch, error) {
	if err := validName(name); err != nil {
		return nil, err
	}

	root, err := os.OpenRoot(filepath.Join(subtree, Launches))
	if err != nil {
		return nil, err
	}

	if err := root.Mkdir(name, 0o755); err != nil {
		_ = root.Close()

		return nil, err
	}

	fd, err := root.OpenFile(name, os.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		err = errors.Join(err, root.Remove(name))
		_ = root.Close()

		return nil, err
	}

	return &Launch{root: root, name: name, fd: fd}, nil
}

// FD is the leaf's descriptor, for SysProcAttr.CgroupFD with UseCgroupFD.
func (l *Launch) FD() int { return int(l.fd.Fd()) }

// Populated says whether any process of the launch runs, as the kernel's cgroup.events says:
// an error is could-not-tell, never empty.
func (l *Launch) Populated() (bool, error) {
	raw, err := l.root.ReadFile(l.name + "/cgroup.events")
	if err != nil {
		return false, err
	}

	return parsePopulated(string(raw))
}

// Pids is how many tasks the launch's leaf is charged for, as its pids.current says: a zombie not
// yet reaped among them, which populated does not count. An error is could-not-tell, never none.
func (l *Launch) Pids() (int, error) {
	raw, err := l.root.ReadFile(l.name + "/pids.current")
	if err != nil {
		return 0, err
	}

	return parsePids(string(raw))
}

// Reap calls reap, which reaps what its caller was handed, until the leaf is charged for no task,
// reading it again every endPoll, or answers ctx's error or a read's. Its caller has ended the
// launch first: a leaf reads unpopulated a moment before its last process can be waited for (the
// kernel leaves the cgroup before it notifies the parent), and until each is reaped it stays
// charged to the launches' pids.max.
func (l *Launch) Reap(ctx context.Context, reap func()) error {
	wait := time.NewTimer(endPoll)
	defer wait.Stop()

	for {
		reap()

		n, err := l.Pids()
		if err != nil {
			return err
		}

		if n == 0 {
			return nil
		}

		wait.Reset(endPoll)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait.C:
		}
	}
}

// endPoll is how often End reads the leaf again while it is populated, and Reap while it is
// charged for a task.
const endPoll = 20 * time.Millisecond

// End kills every process of the launch and answers once none remains, or ctx's error, the
// caller's bound: the kill is asked again while the leaf is populated, since a process forked
// while one pass ran is past it.
func (l *Launch) End(ctx context.Context) error {
	wait := time.NewTimer(endPoll)
	defer wait.Stop()

	for {
		populated, err := l.Populated()
		if err != nil {
			return err
		}

		if !populated {
			return nil
		}

		if err := l.kill(); err != nil {
			return err
		}

		wait.Reset(endPoll)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait.C:
		}
	}
}

func (l *Launch) kill() error {
	f, err := l.root.OpenFile(l.name+"/cgroup.kill", os.O_WRONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}

	_, werr := f.WriteString("1")
	cerr := f.Close()

	return errors.Join(werr, cerr)
}

// Remove closes the leaf's descriptor, so nothing more is cloned into it, and removes it, the
// proof that it is empty: the kernel refuses to remove a populated cgroup (EBUSY). A refused
// Remove keeps the launch's handle, so End and Remove may be asked again.
func (l *Launch) Remove() error {
	_ = l.fd.Close()

	if err := l.root.Remove(l.name); err != nil {
		return err
	}

	return l.root.Close()
}
