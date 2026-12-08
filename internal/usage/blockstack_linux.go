package usage

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// statBacking is the MAJ:MIN of the block device path is (a block device's own
// number, st_rdev) or is on (st_dev), by stat(2) under Root, which opens nothing: an
// open loop device held by its last opener could be torn down at its close.
func (r Reader) statBacking(path string) (string, error) {
	var st unix.Stat_t
	if err := unix.Stat(r.path(path), &st); err != nil {
		return "", err
	}
	dev := st.Dev
	if st.Mode&unix.S_IFMT == unix.S_IFBLK {
		dev = st.Rdev
	}

	return fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev)), nil
}
