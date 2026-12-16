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

// jailUIDProcRoot is where processesOutside reads the host's processes; a test points it at
// a directory of its own.
var jailUIDProcRoot = "/proc"

// processesOutside proves no process this host's pid namespace holds runs with any uid or
// gid in r, as each process's status says it: a process that ended while it was read is
// none, and anything else unread is could-not-tell.
func processesOutside(r jailuid.Range) error {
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

		raw, err := os.ReadFile(filepath.Join(jailUIDProcRoot, e.Name(), "status"))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue
		}

		if err != nil {
			return fmt.Errorf("could not read process %d's ids: %w", pid, err)
		}

		ids, err := statusIDs(string(raw))
		if err != nil {
			return fmt.Errorf("could not read process %d's ids: %w", pid, err)
		}

		for _, id := range ids {
			if id >= r.Min && id < r.End() {
				running = append(running, fmt.Sprintf("%d as %d", pid, id))

				break
			}
		}
	}

	if len(running) > 0 {
		return fmt.Errorf("processes run as uids in it: %s", strings.Join(running, ", "))
	}

	return nil
}

// statusIDs is every id a process's status gives on its Uid and Gid lines: real,
// effective, saved and filesystem, each. A status with either line missing or unread is
// an error.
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
