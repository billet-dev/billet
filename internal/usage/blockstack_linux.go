package usage

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// statBacking is the MAJ:MIN of the block device path is (a block device's own
// number, st_rdev) or is on (st_dev), by stat(2) under Root, which opens nothing: an
// open loop device held by its last opener could be torn down at its close.
//
// A FILE ON NO BLOCK DEVICE (st_dev's major 0) is "" only on a tmpfs or a ramfs,
// which are memory: a btrfs or an overlay also answers an anonymous major 0 for a
// file whose bytes reach a disk the cgroup lists, which could then not be told
// beneath the loop.
func (r Reader) statBacking(path string) (string, error) {
	var st unix.Stat_t
	if err := unix.Stat(r.path(path), &st); err != nil {
		return "", err
	}
	dev := st.Dev
	if st.Mode&unix.S_IFMT == unix.S_IFBLK {
		dev = st.Rdev
	}
	if unix.Major(dev) != 0 {
		return fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev)), nil
	}
	var fsStat unix.Statfs_t
	if err := unix.Statfs(r.path(path), &fsStat); err != nil {
		return "", err
	}
	switch fsStat.Type {
	case unix.TMPFS_MAGIC, unix.RAMFS_MAGIC:
		return "", nil
	}

	return "", errors.New("it is on a filesystem with no block device of its own, so what is beneath it cannot be told")
}
