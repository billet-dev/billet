//go:build linux

package host

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/billet-dev/billet/internal/jailuid"
)

// jailUIDProcRoot is where processesOutside reads the host's processes; a test points it
// at a directory of its own, and inInitPIDNamespace at an answer of its own.
var (
	jailUIDProcRoot     = "/proc"
	inInitPIDNamespace  = initPIDNamespace
	errNotInitNamespace = errors.New("this process is not in the host's first pid namespace, so it sees " +
		"only some of the host's processes; run it on the host")
)

// procPIDInitIno is the kernel's fixed inode of the first pid namespace (PROC_PID_INIT_INO,
// include/linux/proc_ns.h).
const procPIDInitIno = 0xEFFFFFFC

// initPIDNamespace says this process is in the host's first pid namespace, whose /proc
// lists every process on the host.
func initPIDNamespace() (bool, error) {
	var st syscall.Stat_t
	if err := syscall.Stat("/proc/self/ns/pid", &st); err != nil {
		return false, fmt.Errorf("could not tell which pid namespace this process is in: %w", err)
	}

	return st.Ino == procPIDInitIno, nil
}

// processesOutside proves no thread on the host runs with any uid or gid in r, as each
// thread's status says it, every thread's since a thread can change its own credentials.
// Only from the host's first pid namespace, whose /proc lists them all. A process or a
// thread that ended while it was read is none, and anything else unread is could-not-tell.
func processesOutside(r jailuid.Range) error {
	init, err := inInitPIDNamespace()
	if err != nil {
		return err
	}

	if !init {
		return errNotInitNamespace
	}

	entries, err := os.ReadDir(jailUIDProcRoot)
	if err != nil {
		return fmt.Errorf("could not list the host's processes: %w", err)
	}

	var running []string

	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}

		found, err := threadInRange(filepath.Join(jailUIDProcRoot, e.Name()), r)
		if err != nil {
			return fmt.Errorf("could not read process %d's ids: %w", pid, err)
		}

		if found >= 0 {
			running = append(running, fmt.Sprintf("%d as %d", pid, found))
		}
	}

	if len(running) > 0 {
		return fmt.Errorf("processes run as uids in it: %s", strings.Join(running, ", "))
	}

	return nil
}

// threadInRange answers an id in r that one of the process's threads runs with, or -1.
func threadInRange(proc string, r jailuid.Range) (int, error) {
	tasks, err := os.ReadDir(filepath.Join(proc, "task"))
	if gone(err) {
		return -1, nil
	}

	if err != nil {
		return -1, err
	}

	for _, task := range tasks {
		raw, err := os.ReadFile(filepath.Join(proc, "task", task.Name(), "status"))
		if gone(err) {
			continue
		}

		if err != nil {
			return -1, err
		}

		ids, err := statusIDs(string(raw))
		if err != nil {
			return -1, err
		}

		for _, id := range ids {
			if id >= r.Min && id < r.End() {
				return id, nil
			}
		}
	}

	return -1, nil
}

// gone says a read failed because what it read ended.
func gone(err error) bool { return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) }

// statusIDs is every id a status gives on its Uid and Gid lines: real, effective, saved
// and filesystem, each. A status with either line missing or unread is an error.
func statusIDs(status string) ([]int, error) {
	var ids []int

	found := 0

	for line := range strings.SplitSeq(status, "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok || (key != "Uid" && key != "Gid") {
			continue
		}

		fields := strings.Fields(rest)
		if len(fields) != 4 {
			return nil, fmt.Errorf("its %s line has %d ids", key, len(fields))
		}

		for _, f := range fields {
			id, err := strconv.ParseUint(f, 10, 32)
			if err != nil {
				return nil, fmt.Errorf("its %s line holds %q", key, f)
			}

			ids = append(ids, int(id))
		}

		found++
	}

	if found != 2 {
		return nil, errors.New("its status gives no Uid and Gid lines")
	}

	return ids, nil
}
