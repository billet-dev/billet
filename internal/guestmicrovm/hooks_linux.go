//go:build linux

package guestmicrovm

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// processes lists every process this guest's /proc shows: in a MicroVM's container, its
// own processes alone. A /proc that hides other users' processes from this one (hidepid)
// is refused, since it could show the agent alone beside a process it hides.
func processes() ([]int, error) {
	if err := procShowsAll(); err != nil {
		return nil, err
	}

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

// procShowsAll refuses a /proc mounted to hide processes: its super options naming hidepid
// other than off or 0, or subset.
func procShowsAll() error {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	defer f.Close()

	s := bufio.NewScanner(f)
	for s.Scan() {
		// mountinfo: id parent major:minor root mountpoint options ... - fstype source super.
		before, after, ok := strings.Cut(s.Text(), " - ")
		fields, tail := strings.Fields(before), strings.Fields(after)

		if !ok || len(fields) < 5 || fields[4] != "/proc" || len(tail) < 3 || tail[0] != "proc" {
			continue
		}

		for _, opt := range strings.Split(tail[2], ",") {
			name, value, _ := strings.Cut(opt, "=")
			if (name == "hidepid" && value != "0" && value != "off") || name == "subset" {
				return fmt.Errorf("/proc is mounted with %s, which can hide a process", opt)
			}
		}

		return nil
	}

	if err := s.Err(); err != nil {
		return err
	}

	return errors.New("/proc is not mounted as procfs")
}

// mixIntoPool writes b to /dev/urandom, which mixes it into the kernel's input pool and
// credits it no entropy: what the guest draws after the generator's next reseed depends on
// it, a draw right after it does not.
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

// drawKernel fills b from the kernel's getrandom, never from a generator of this process's:
// one seeded before the capture would draw the same in every fork.
func drawKernel(b []byte) error {
	for len(b) > 0 {
		n, err := unix.Getrandom(b, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}

		if err != nil {
			return err
		}

		b = b[n:]
	}

	return nil
}
