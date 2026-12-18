//go:build darwin

package tart

import (
	"golang.org/x/sys/unix"
)

// readStoreVolume reads what dir's volume says of itself: its mount by statfs, over its identity by stat.
func readStoreVolume(dir string) (storeVolume, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		return storeVolume{}, err
	}

	v, err := readStoreIdentity(dir)
	if err != nil {
		return storeVolume{}, err
	}

	v.Mount = unix.ByteSliceToString(fs.Mntonname[:])
	v.FSType = unix.ByteSliceToString(fs.Fstypename[:])
	v.IgnoresOwners = fs.Flags&unix.MNT_IGNORE_OWNERSHIP != 0
	v.RootFS = fs.Flags&unix.MNT_ROOTFS != 0

	return v, nil
}
