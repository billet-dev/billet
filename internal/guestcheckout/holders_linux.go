//go:build linux

package guestcheckout

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// HomeHolders finds and ends the processes that hold the owner's home mounted at Target
// (#514): a task whose working directory or root is on it, a file a task has open on it, or
// a file of it a process maps. A home held is never unmounted (the unmount is not lazy, and
// answers EBUSY): a suspend names them, or ends them at its owner's asking.
//
// NOTHING ON THE HOME IS ASKED OF ITS SERVER: what a task holds is judged by statx with
// AT_STATX_DONT_SYNC of the link procfs gives it (the mount it is on, and the device, which a
// bind of the home elsewhere shares), and the device a mapping names, never by a call that
// revalidates, so a home whose store stopped answering does not hang the scan. What cannot be
// read of a task that has not exited is could-not-tell, never a task that holds nothing.
type HomeHolders struct {
	Target string
	// Proc is procfs' mount; empty is /proc.
	Proc string
	// Kept are the cgroups whose processes are never ended, KeptCgroups for nil: a kept
	// service that holds the home refuses the end, never dies of it.
	Kept []string
	// self is this process, never a holder; zero is os.Getpid.
	self int
}

func (h HomeHolders) proc() string {
	if h.Proc == "" {
		return "/proc"
	}

	return h.Proc
}

// homeID is the home's mount: its id and its device. Mounted false where nothing is
// mounted at the target, or what is mounted there is its parent's filesystem.
type homeID struct {
	mounted bool
	mntID   uint64
	major   uint32
	minor   uint32
}

// identify reads what is mounted at the target, never asking its server.
func (h HomeHolders) identify() (homeID, error) {
	var st, parent unix.Statx_t

	mask := unix.STATX_MNT_ID | unix.STATX_INO

	if err := unix.Statx(unix.AT_FDCWD, h.Target, unix.AT_STATX_DONT_SYNC|unix.AT_SYMLINK_NOFOLLOW, mask,
		&st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return homeID{}, nil
		}

		return homeID{}, fmt.Errorf("guestcheckout: statx %s: %w", h.Target, err)
	}

	if err := unix.Statx(unix.AT_FDCWD, filepath.Dir(filepath.Clean(h.Target)), unix.AT_STATX_DONT_SYNC, mask,
		&parent); err != nil {
		return homeID{}, fmt.Errorf("guestcheckout: statx %s's parent: %w", h.Target, err)
	}

	if st.Mask&unix.STATX_MNT_ID == 0 || parent.Mask&unix.STATX_MNT_ID == 0 {
		return homeID{}, errors.New("guestcheckout: the kernel named no mount id for the home")
	}

	if st.Mnt_id == parent.Mnt_id {
		return homeID{}, nil
	}

	return homeID{mounted: true, mntID: st.Mnt_id, major: st.Dev_major, minor: st.Dev_minor}, nil
}

// List names every process that holds the home whose mount is mount, each once, by the first
// way one of its tasks holds it; none where nothing is mounted at the target, and another
// mount there is an error, never that mount's holders. A process that exits during the scan
// holds nothing.
func (h HomeHolders) List(ctx context.Context, mount uint64) ([]Holder, error) {
	id, err := h.mounted(mount)
	if err != nil || !id.mounted {
		return nil, err
	}

	return h.list(ctx, id)
}

// mounted is what is mounted at the target, held to mount.
func (h HomeHolders) mounted(mount uint64) (homeID, error) {
	id, err := h.identify()
	if err != nil {
		return id, err
	}

	// A MOUNT RECORDED AND NOW GONE FROM THE TARGET IS NOT NO HOLDER: it may live on
	// elsewhere, and what holds it there cannot be told from here.
	if !id.mounted {
		if mount != 0 {
			return homeID{}, fmt.Errorf("guestcheckout: %s no longer holds the home that was found there", h.Target)
		}

		return id, nil
	}

	if id.mntID != mount {
		return homeID{}, fmt.Errorf("guestcheckout: %s holds another mount than the home that was found there",
			h.Target)
	}

	return id, nil
}

// list scans procfs for holders of id.
func (h HomeHolders) list(ctx context.Context, id homeID) ([]Holder, error) {
	entries, err := os.ReadDir(h.proc())
	if err != nil {
		return nil, fmt.Errorf("guestcheckout: list the processes: %w", err)
	}

	self := h.self
	if self == 0 {
		self = os.Getpid()
	}

	var holders []Holder

	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 || pid == self {
			continue
		}

		start, err := h.startOf(pid)
		if gone(err) {
			continue
		} else if err != nil {
			return nil, err
		}

		path, held, err := h.holds(ctx, pid, id)
		if err != nil {
			return nil, err
		}

		if !held {
			continue
		}

		holders = append(holders, Holder{PID: pid, User: h.userOf(pid), Command: h.commandOf(pid),
			Path: Name(path), start: start})
	}

	return holders, nil
}

// gone says err is a process or a task that exited while it was read.
func gone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) || errors.Is(err, unix.ENOENT) ||
		errors.Is(err, unix.ESRCH)
}

// startOf is pid's start time, in clock ticks since boot: with its pid, what names one
// process for its life.
func (h HomeHolders) startOf(pid int) (uint64, error) {
	raw, err := os.ReadFile(filepath.Join(h.proc(), strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}

	field, err := statField(raw, 22)
	if err != nil {
		return 0, fmt.Errorf("guestcheckout: process %d's stat: %w", pid, err)
	}

	start, err := strconv.ParseUint(field, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("guestcheckout: process %d's stat names no start time", pid)
	}

	return start, nil
}

// holds answers how pid holds the home, if any of its tasks does: a working directory, a
// root, an open file, or a mapping. A process or task gone holds nothing; anything else
// unread is an error.
func (h HomeHolders) holds(ctx context.Context, pid int, id homeID) (string, bool, error) {
	dir := filepath.Join(h.proc(), strconv.Itoa(pid))

	tasks, err := os.ReadDir(filepath.Join(dir, "task"))
	if gone(err) {
		return "", false, nil
	} else if err != nil {
		return "", false, fmt.Errorf("guestcheckout: list process %d's tasks: %w", pid, err)
	}

	for _, task := range tasks {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}

		path, held, err := h.taskHolds(ctx, filepath.Join(dir, "task", task.Name()), id)
		if err != nil {
			return "", false, fmt.Errorf("guestcheckout: process %d: %w", pid, err)
		}

		if held {
			return path, true, nil
		}
	}

	// ONE MEMORY A PROCESS, READ THROUGH ITS FIRST TASK THAT SHOWS ANY: a leader that exited
	// before its threads shows none, and its threads' mappings are still the process's.
	for _, task := range tasks {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}

		path, held, read, err := taskMaps(ctx, filepath.Join(dir, "task", task.Name()), id)
		if gone(err) {
			continue
		} else if err != nil {
			return "", false, fmt.Errorf("guestcheckout: read process %d's mappings: %w", pid, err)
		}

		if held || read {
			return path, held, nil
		}
	}

	return "", false, nil
}

// taskMaps answers how the task at dir's mappings hold the home, if they do, and whether
// they showed any mapping at all.
func taskMaps(ctx context.Context, dir string, id homeID) (string, bool, bool, error) {
	maps, err := os.Open(filepath.Join(dir, "maps"))
	if err != nil {
		return "", false, false, err
	}
	defer func() { _ = maps.Close() }()

	counted := &countingReader{r: maps}

	path, held, err := mapsHold(ctx, counted, id)

	return path, held, counted.n > 0, err
}

// countingReader counts what is read through it.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n

	return n, err
}

// taskHolds answers how the task at dir holds the home, if it does.
func (h HomeHolders) taskHolds(ctx context.Context, dir string, id homeID) (string, bool, error) {
	for _, link := range []string{"cwd", "root"} {
		on, err := onHome(filepath.Join(dir, link), id)
		if gone(err) {
			return "", false, nil
		} else if err != nil {
			return "", false, err
		}

		if on {
			return readlinkOr(filepath.Join(dir, link), link), true, nil
		}
	}

	fds, err := os.ReadDir(filepath.Join(dir, "fd"))
	if gone(err) {
		return "", false, nil
	} else if err != nil {
		return "", false, fmt.Errorf("list a task's files: %w", err)
	}

	for _, fd := range fds {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}

		link := filepath.Join(dir, "fd", fd.Name())

		on, err := onHome(link, id)
		if gone(err) || errors.Is(err, unix.EBADF) {
			continue
		} else if err != nil {
			return "", false, err
		}

		if on {
			return readlinkOr(link, "an open file"), true, nil
		}
	}

	return "", false, nil
}

// onHome says the file a procfs link leads to is on id's mount, or on its device through
// another mount of it, asking nothing of its server.
func onHome(link string, id homeID) (bool, error) {
	var st unix.Statx_t

	if err := unix.Statx(unix.AT_FDCWD, link, unix.AT_STATX_DONT_SYNC, unix.STATX_MNT_ID, &st); err != nil {
		return false, err
	}

	if st.Mask&unix.STATX_MNT_ID == 0 {
		return false, errors.New("the kernel named no mount id for a task's file")
	}

	return st.Mnt_id == id.mntID || (st.Dev_major == id.major && st.Dev_minor == id.minor), nil
}

// mapsHold answers the path of a mapping on id's device, if one is, reading maps a line at
// a time within ctx; a mappings file that cannot be read whole is could-not-tell.
func mapsHold(ctx context.Context, maps io.Reader, id homeID) (string, bool, error) {
	sc := bufio.NewScanner(maps)
	sc.Buffer(make([]byte, 0, 4096), 1<<20)

	for sc.Scan() {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}

		fields := strings.Fields(sc.Text())
		if len(fields) < 6 || fields[4] == "0" {
			continue
		}

		if sameDevice(fields[3], id) {
			return strings.Join(fields[5:], " "), true, nil
		}
	}

	return "", false, sc.Err()
}

// sameDevice says a maps line's major:minor, in hex, is id's.
func sameDevice(dev string, id homeID) bool {
	major, minor, ok := strings.Cut(dev, ":")
	if !ok {
		return false
	}

	maj, err1 := strconv.ParseUint(major, 16, 32)
	minr, err2 := strconv.ParseUint(minor, 16, 32)

	return err1 == nil && err2 == nil && maj == uint64(id.major) && minr == uint64(id.minor)
}

// readlinkOr is a process link's target, or what if it cannot be read.
func readlinkOr(link, what string) string {
	target, err := os.Readlink(link)
	if err != nil || target == "" {
		return what
	}

	return target
}

// commandOf is pid's command's name, or "?" where it cannot be read.
func (h HomeHolders) commandOf(pid int) string {
	raw, err := os.ReadFile(filepath.Join(h.proc(), strconv.Itoa(pid), "comm"))
	if name := Name(strings.TrimSpace(string(raw))); err == nil && name != "" {
		return name
	}

	return "?"
}

// userOf is the account pid runs as, by name where the guest's accounts name it, by number
// otherwise, or "?" where it cannot be read.
func (h HomeHolders) userOf(pid int) string {
	raw, err := os.ReadFile(filepath.Join(h.proc(), strconv.Itoa(pid), "status"))
	if err != nil {
		return "?"
	}

	for line := range strings.SplitSeq(string(raw), "\n") {
		rest, ok := strings.CutPrefix(line, "Uid:")
		if !ok {
			continue
		}

		fields := strings.Fields(rest)
		if len(fields) == 0 {
			break
		}

		if u, err := user.LookupId(fields[0]); err == nil && u.Username != "" {
			return Name(u.Username)
		}

		return Name(fields[0])
	}

	return "?"
}

// kept says pid runs in a cgroup the barrier keeps running, from its /proc/<pid>/cgroup
// (cgroup v2's one line, "0::<path>"): as the freezer keeps it, a kept unit's children being
// frozen, never kept.
func (h HomeHolders) kept(pid int) (bool, error) {
	raw, err := os.ReadFile(filepath.Join(h.proc(), strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return false, fmt.Errorf("guestcheckout: read process %d's cgroup: %w", pid, err)
	}

	path, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "0::/")
	if !ok || strings.Contains(path, "\n") {
		return false, fmt.Errorf("guestcheckout: process %d's cgroup is not one cgroup v2 path", pid)
	}

	kept := h.Kept
	if kept == nil {
		kept = KeptCgroups
	}

	for _, k := range kept {
		if path == k {
			return true, nil
		}
	}

	return false, nil
}

// endPoll is how often a holder's end is read back.
const endPoll = 50 * time.Millisecond

// End sends SIGKILL to each of holders, through a pidfd proved to be the very process the
// scan named (its pid and its start time) and still a holder, so a pid the kernel gave to
// another process is never signalled; and waits, within ctx, until nothing holds the home,
// the whole guest scanned again. A frozen process still dies of SIGKILL (cgroup v2).
func (h HomeHolders) End(ctx context.Context, mount uint64, holders []Holder) ([]Holder, error) {
	id, err := h.mounted(mount)
	if err != nil || !id.mounted {
		return nil, err
	}

	// A KEPT HOLDER REFUSES THE END BEFORE ANY HOLDER IS SIGNALLED, so nothing dies for an end
	// that is refused. Each is asked again beside its signal, which a pidfd binds to it.
	for _, hd := range holders {
		// ONLY THE PROCESS THE SCAN NAMED: one gone, or another under its pid, holds nothing
		// of the scan's, and kill skips it.
		if start, err := h.startOf(hd.PID); gone(err) || (err == nil && start != hd.start) {
			continue
		}

		kept, err := h.kept(hd.PID)
		if gone(err) {
			continue
		}

		if err != nil || kept {
			return nil, errors.Join(fmt.Errorf("guestcheckout: process %d holds the home and runs in a cgroup the "+
				"barrier keeps running, so no holder is ended", hd.PID), err)
		}
	}

	// signalled is each holder sent its end (#1685): what the barrier may say it ended, once it holds the
	// home no more.
	var signalled []Holder

	for _, hd := range holders {
		if err := ctx.Err(); err != nil {
			return signalled, err
		}

		sent, err := h.kill(ctx, hd, id)
		if sent {
			signalled = append(signalled, hd)
		}

		if err != nil {
			return signalled, err
		}
	}

	poll := time.NewTicker(endPoll)
	defer poll.Stop()

	for {
		left, err := h.list(ctx, id)
		if err != nil {
			return signalled, err
		}

		if len(left) == 0 {
			return signalled, nil
		}

		select {
		case <-ctx.Done():
			return signalled, fmt.Errorf("guestcheckout: %d processes still hold the home: %w", len(left), ctx.Err())
		case <-poll.C:
		}
	}
}

// kill signals hd's process through a pidfd, once the pidfd's process is proved the one the
// scan named and still a holder, and says whether it was sent its end. A holder the scan named
// with no start time is never signalled.
func (h HomeHolders) kill(ctx context.Context, hd Holder, id homeID) (bool, error) {
	if hd.start == 0 {
		return false, fmt.Errorf("guestcheckout: process %d was named without what proves it the same process", hd.PID)
	}

	fd, err := unix.PidfdOpen(hd.PID, 0)
	if gone(err) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("guestcheckout: open process %d: %w", hd.PID, err)
	}
	defer func() { _ = unix.Close(fd) }()

	// THE PIDFD FIRST, THEN THE PROOF: a pid reused before the open has another start time,
	// and one reused after it is not the pidfd's process.
	start, err := h.startOf(hd.PID)
	if gone(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}

	if start != hd.start {
		return false, nil
	}

	_, held, err := h.holds(ctx, hd.PID, id)
	if err != nil || !held {
		return false, err
	}

	// NEVER A PROCESS THE BARRIER KEEPS RUNNING: the end is refused, and the home stays held.
	// One gone since holds nothing.
	if kept, err := h.kept(hd.PID); gone(err) {
		return false, nil
	} else if err != nil || kept {
		return false, errors.Join(fmt.Errorf("guestcheckout: process %d holds the home and runs in a cgroup the "+
			"barrier keeps running, so it is not ended", hd.PID), err)
	}

	// THE LAST WORD IS THE BOUND'S: nothing is signalled after it.
	if err := ctx.Err(); err != nil {
		return false, err
	}

	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !gone(err) {
		return false, fmt.Errorf("guestcheckout: end process %d: %w", hd.PID, err)
	}

	return true, nil
}
