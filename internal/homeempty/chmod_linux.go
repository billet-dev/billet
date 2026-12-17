//go:build linux

package homeempty

import (
	"errors"
	"strconv"

	"golang.org/x/sys/unix"
)

// chmodPinned makes dir's directory name its owner's (0700) through a descriptor that names it
// without following a link (O_PATH, O_NOFOLLOW), proved the directory st read, and changed through
// the descriptor's own /proc link, so a link put at name meanwhile is never followed. Linux's
// fchmodat takes no AT_SYMLINK_NOFOLLOW.
func chmodPinned(dir int, name string, st *unix.Stat_t) error {
	fd, err := unix.Openat(dir, name, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)

	var pinned unix.Stat_t
	if err := unix.Fstat(fd, &pinned); err != nil {
		return err
	}

	if pinned.Dev != st.Dev || pinned.Ino != st.Ino {
		return errors.New("homeempty: a directory changed while it was made its owner's")
	}

	return unix.Chmod("/proc/self/fd/"+strconv.Itoa(fd), 0o700)
}
