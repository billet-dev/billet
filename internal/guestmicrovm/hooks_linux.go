//go:build linux

package guestmicrovm

import (
	"errors"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// processes lists every process this guest's /proc shows: in a MicroVM's container, its
// own processes alone.
func processes() ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}

	var pids []int

	for _, e := range entries {
		if pid, err := strconv.Atoi(e.Name()); err == nil && e.IsDir() {
			pids = append(pids, pid)
		}
	}

	if len(pids) == 0 {
		return nil, errors.New("/proc lists no process, not even this one")
	}

	return pids, nil
}

// mixIntoPool writes b to /dev/urandom, which mixes it into the kernel's input pool and
// credits it no entropy: a value of the node's the fork's own are drawn after, so they
// are its own even were the kernel's reseed to have been missed.
func mixIntoPool(b []byte) error {
	fd, err := unix.Open("/dev/urandom", unix.O_WRONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}

	n, err := unix.Write(fd, b)

	if cerr := unix.Close(fd); err == nil {
		err = cerr
	}

	if err == nil && n != len(b) {
		err = errors.New("a short write to the pool")
	}

	return err
}
