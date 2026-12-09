//go:build linux

package retirement

import (
	"fmt"
	"io"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// lockHolder says who holds the flock on f, as the kernel lists it in /proc/locks
// (measured on billet-testenv, kernel 7.0, 2026-12-09: `N: FLOCK  ADVISORY  WRITE
// PID 103:01:101574 0 EOF`, the pid the process that took it).
func lockHolder(f *os.File) string {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return fmt.Sprintf("another process (who could not be told: %v)", err)
	}

	locks, err := readProc("/proc/locks", maxLocksBytes)
	if err != nil {
		return fmt.Sprintf("another process (who could not be told: %v)", err)
	}

	key := fmt.Sprintf("%02x:%02x:%d", unix.Major(st.Dev), unix.Minor(st.Dev), st.Ino)

	return describeHolder(string(locks), key, func(pid int) (string, error) {
		raw, err := readProc("/proc/"+strconv.Itoa(pid)+"/cmdline", 4*maxCmdlineBytes)
		if err != nil {
			return "", err
		}

		return sayCmdline(raw), nil
	})
}

// readProc reads a procfs file whole, up to limit bytes: procfs reports no size, and
// regularfile refuses a pseudo-filesystem by design.
func readProc(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	defer func() { _ = f.Close() }()

	return io.ReadAll(io.LimitReader(f, limit))
}
