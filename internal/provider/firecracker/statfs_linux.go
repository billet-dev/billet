//go:build linux

package firecracker

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// statfsFree is the bytes free to an unprivileged writer in the filesystem holding path, and
// that filesystem's device.
func statfsFree(path string) (uint64, uint64, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		return 0, 0, fmt.Errorf("firecracker: read how much room %s has: %w", path, err)
	}

	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, 0, fmt.Errorf("firecracker: read which filesystem %s is on: %w", path, err)
	}

	if fs.Bsize <= 0 {
		return 0, 0, fmt.Errorf("firecracker: %s reports a block size of %d", path, fs.Bsize)
	}

	return fs.Bavail * uint64(fs.Bsize), st.Dev, nil
}
