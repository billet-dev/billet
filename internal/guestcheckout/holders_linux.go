//go:build linux

package guestcheckout

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// HomeHolders finds and ends the processes that hold the owner's home mounted at Target
// (#514): a working directory or a root on it, a file open on it, or a file of it mapped. A
// home held is never unmounted (the unmount is not lazy, and answers EBUSY): a suspend names
// them, or ends them at its owner's asking.
//
// NOTHING ON THE HOME IS ASKED OF ITS SERVER: what a process holds is judged by the mount it
// is on (its fdinfo's mnt_id, statx's mount id with AT_STATX_DONT_SYNC) and the device a
// mapping names, never by a stat that revalidates, so a home whose store stopped answering
// does not hang the scan.
type HomeHolders struct {
	Target string
	// Proc is procfs' mount; empty is /proc.
	Proc string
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

	if err := unix.Statx(unix.AT_FDCWD, filepath.Dir(h.Target), unix.AT_STATX_DONT_SYNC, mask,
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

// List names every process that holds the home, each once, by the first way it holds it;
// none where nothing is mounted at the target. A process gone during the scan holds nothing.
func (h HomeHolders) List(ctx context.Context) ([]Holder, error) {
	id, err := h.identify()
	if err != nil || !id.mounted {
		return nil, err
	}

	return h.list(ctx, id, nil)
}

// list scans procfs for holders of id, of only the pids in only when it names any.
func (h HomeHolders) list(ctx context.Context, id homeID, only []int) ([]Holder, error) {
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
		if err != nil || pid <= 0 || pid == self || (only != nil && !slices.Contains(only, pid)) {
			continue
		}

		path, held, err := h.holds(pid, id)
		if err != nil {
			return nil, err
		}

		if !held {
			continue
		}

		holders = append(holders, Holder{PID: pid, User: h.userOf(pid), Command: h.commandOf(pid),
			Path: Name(path)})
	}

	return holders, nil
}

// gone says err is a process that exited while it was read.
func gone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// holds answers how pid holds the home, if it does: its working directory, its root, an
// open file or a mapping. A process gone holds nothing; anything else unread is an error.
func (h HomeHolders) holds(pid int, id homeID) (string, bool, error) {
	dir := filepath.Join(h.proc(), strconv.Itoa(pid))

	for _, link := range []string{"cwd", "root"} {
		if on, err := onMount(filepath.Join(dir, link), id); gone(err) || errors.Is(err, unix.EACCES) {
			continue
		} else if err != nil {
			return "", false, err
		} else if on {
			return readlinkOr(filepath.Join(dir, link), link), true, nil
		}
	}

	fds, err := os.ReadDir(filepath.Join(dir, "fdinfo"))
	if gone(err) {
		return "", false, nil
	} else if err != nil {
		return "", false, fmt.Errorf("guestcheckout: list process %d's files: %w", pid, err)
	}

	for _, fd := range fds {
		raw, err := os.ReadFile(filepath.Join(dir, "fdinfo", fd.Name()))
		if gone(err) {
			continue
		} else if err != nil {
			return "", false, fmt.Errorf("guestcheckout: read process %d's file %s: %w", pid, fd.Name(), err)
		}

		if mnt, ok := fdinfoMount(raw); ok && mnt == id.mntID {
			return readlinkOr(filepath.Join(dir, "fd", fd.Name()), "an open file"), true, nil
		}
	}

	maps, err := os.ReadFile(filepath.Join(dir, "maps"))
	if gone(err) {
		return "", false, nil
	} else if err != nil {
		return "", false, fmt.Errorf("guestcheckout: read process %d's mappings: %w", pid, err)
	}

	if path, ok := mapsHold(maps, id); ok {
		return path, true, nil
	}

	return "", false, nil
}

// onMount says the directory a process link leads to is on id's mount, asking nothing of
// its server.
func onMount(link string, id homeID) (bool, error) {
	var st unix.Statx_t

	if err := unix.Statx(unix.AT_FDCWD, link, unix.AT_STATX_DONT_SYNC, unix.STATX_MNT_ID, &st); err != nil {
		return false, err
	}

	if st.Mask&unix.STATX_MNT_ID == 0 {
		return false, errors.New("guestcheckout: the kernel named no mount id for a process's directory")
	}

	return st.Mnt_id == id.mntID, nil
}

// fdinfoMount is the mount id an fdinfo names.
func fdinfoMount(raw []byte) (uint64, bool) {
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		if v, ok := bytes.CutPrefix(line, []byte("mnt_id:")); ok {
			id, err := strconv.ParseUint(string(bytes.TrimSpace(v)), 10, 64)

			return id, err == nil
		}
	}

	return 0, false
}

// mapsHold answers the path of a mapping on id's device, if one is.
func mapsHold(maps []byte, id homeID) (string, bool) {
	want := fmt.Sprintf("%02x:%02x", id.major, id.minor)

	sc := bufio.NewScanner(bytes.NewReader(maps))
	sc.Buffer(make([]byte, 0, 4096), 1<<20)

	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 6 || fields[4] == "0" {
			continue
		}

		if dev := fields[3]; dev == want || sameDevice(dev, id) {
			return strings.Join(fields[5:], " "), true
		}
	}

	return "", false
}

// sameDevice says a maps line's major:minor, in hex, is id's.
func sameDevice(dev string, id homeID) bool {
	major, minor, ok := strings.Cut(dev, ":")
	if !ok {
		return false
	}

	maj, err1 := strconv.ParseUint(major, 16, 32)
	minr, err2 := strconv.ParseUint(minor, 16, 32)

	return err1 == nil && err2 == nil && uint32(maj) == id.major && uint32(minr) == id.minor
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

// endPoll is how often a holder's end is read back.
const endPoll = 50 * time.Millisecond

// End sends SIGKILL to each of holders that still holds the home, through a pidfd opened and
// then proved to be a process that holds it, so a pid the kernel gave to another process is
// never signalled; and waits, within ctx, until none of them holds it. A frozen process
// still dies of SIGKILL (cgroup v2).
func (h HomeHolders) End(ctx context.Context, holders []Holder) error {
	id, err := h.identify()
	if err != nil || !id.mounted {
		return err
	}

	pids := make([]int, 0, len(holders))
	for _, hd := range holders {
		pids = append(pids, hd.PID)
	}

	for _, pid := range pids {
		if err := h.kill(pid, id); err != nil {
			return err
		}
	}

	poll := time.NewTicker(endPoll)
	defer poll.Stop()

	for {
		left, err := h.list(ctx, id, pids)
		if err != nil {
			return err
		}

		if len(left) == 0 {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("guestcheckout: %d processes still hold the home: %w", len(left), ctx.Err())
		case <-poll.C:
		}
	}
}

// kill signals pid through a pidfd, once the pidfd's process is proved to hold the home.
func (h HomeHolders) kill(pid int, id homeID) error {
	fd, err := unix.PidfdOpen(pid, 0)
	if gone(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("guestcheckout: open process %d: %w", pid, err)
	}
	defer func() { _ = unix.Close(fd) }()

	// THE PIDFD FIRST, THEN THE PROOF: a pid reused before the open is a process that does
	// not hold the home, and one reused after it is not the pidfd's.
	_, held, err := h.holds(pid, id)
	if err != nil || !held {
		return err
	}

	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !gone(err) {
		return fmt.Errorf("guestcheckout: end process %d: %w", pid, err)
	}

	return nil
}
