package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// statxProc is unix.Statx, a seam so a test can refuse a descriptor as a filesystem does.
var statxProc = unix.Statx

// ledgerHolders names every process with a descriptor open on the ledger at path, by the
// file's device and inode and never by a process's name: a billet that opens no ledger (a
// guest's, the browser gateway's, the uplink shaper's) is not one, and a program that is
// not billet is. A process that exits meanwhile holds nothing; anything else unread is an
// error, never no holder. Every task is asked, since a thread may have a table of its own
// and a process's first thread may have exited before the others.
func ledgerHolders(ctx context.Context, path string) ([]ledgerHolder, error) {
	var ledger unix.Statx_t

	switch err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_INO|unix.STATX_TYPE,
		&ledger); {
	case errors.Is(err, unix.ENOENT):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("inspect %s: %w", path, err)
	case ledger.Mode&unix.S_IFMT != unix.S_IFREG:
		return nil, fmt.Errorf("%s is not a regular file", path)
	}

	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, fmt.Errorf("list the host's processes: %w", err)
	}

	var holders []ledgerHolder

	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}

		if err := ctx.Err(); err != nil {
			return nil, err
		}

		holds, err := processHolds(pid, &ledger)
		if err != nil {
			return nil, fmt.Errorf("process %d: %w", pid, err)
		}

		if holds {
			holders = append(holders, ledgerHolder{PID: pid, Command: holderCommand(pid)})
		}
	}

	slices.SortFunc(holders, func(a, b ledgerHolder) int { return a.PID - b.PID })

	return holders, nil
}

func processHolds(pid int, ledger *unix.Statx_t) (bool, error) {
	tasks := filepath.Join(procRoot, strconv.Itoa(pid), "task")

	tids, err := os.ReadDir(tasks)
	if exited(err) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	for _, tid := range tids {
		dir := filepath.Join(tasks, tid.Name(), "fd")

		fds, err := os.ReadDir(dir)
		if exited(err) {
			continue
		}

		if err != nil {
			return false, err
		}

		for _, fd := range fds {
			holds, err := descriptorIs(filepath.Join(dir, fd.Name()), ledger)
			if err != nil || holds {
				return holds, err
			}
		}
	}

	return false, nil
}

// descriptorIs reports whether a descriptor of procfs' is the ledger's file, asking no
// server: a descriptor on a store that stopped answering must not hang an upgrade.
func descriptorIs(link string, ledger *unix.Statx_t) (bool, error) {
	var st unix.Statx_t

	err := statxProc(unix.AT_FDCWD, link, unix.AT_STATX_DONT_SYNC, unix.STATX_INO|unix.STATX_TYPE, &st)
	if err == nil {
		return st.Ino == ledger.Ino && st.Dev_major == ledger.Dev_major && st.Dev_minor == ledger.Dev_minor, nil
	}

	if exited(err) {
		return false, nil
	}

	// A FILESYSTEM THAT REFUSES THIS PROCESS IS NOT THE LEDGER'S, whose file it has just
	// inspected: another account's FUSE mount refuses root, and a dead one or a stale NFS
	// handle answers nobody. The link itself must be readable, or what refused was the
	// kernel guarding the process, which says nothing about its files.
	if errors.Is(err, unix.EACCES) || errors.Is(err, unix.ENOTCONN) || errors.Is(err, unix.ESTALE) {
		_, linkErr := os.Readlink(link)
		if linkErr == nil || exited(linkErr) {
			return false, nil
		}
	}

	return false, fmt.Errorf("inspect %s: %w", link, err)
}

// exited reports a read that failed because the process, the thread or the descriptor is
// gone.
func exited(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ESRCH)
}

// holderCommand is what a holder is called: the kernel's name for it, and for billet the
// words of its command, never an argument, which may be anyone's secret.
func holderCommand(pid int) string {
	dir := filepath.Join(procRoot, strconv.Itoa(pid))

	comm, err := os.ReadFile(filepath.Join(dir, "comm"))
	if err != nil {
		return "a process whose name could not be read"
	}

	name := strings.ToValidUTF8(strings.TrimSpace(string(comm)), "?")
	if name != "billet" {
		return strconv.Quote(name)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "cmdline"))
	if err != nil {
		return name
	}

	args := strings.Split(string(raw), "\x00")

	return strings.Join(append([]string{name}, commandWords(args[1:])...), " ")
}

// commandWords is the leading words of a billet command line that can only be a command's
// name: lower-case letters and hyphens, at most three, and nothing from the first flag or
// value on.
func commandWords(args []string) []string {
	var words []string

	for _, arg := range args {
		if len(words) == 3 || arg == "" || arg[0] == '-' ||
			strings.Trim(arg, "abcdefghijklmnopqrstuvwxyz-") != "" {
			break
		}

		words = append(words, arg)
	}

	return words
}
