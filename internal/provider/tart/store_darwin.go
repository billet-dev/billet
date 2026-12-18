//go:build darwin

package tart

import (
	"golang.org/x/sys/unix"
)

// readStoreVolume reads what dir's volume says of itself, by statfs and stat.
func readStoreVolume(dir string) (storeVolume, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		return storeVolume{}, err
	}

	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return storeVolume{}, err
	}

	return storeVolume{
		Mount:         unix.ByteSliceToString(fs.Mntonname[:]),
		FSType:        unix.ByteSliceToString(fs.Fstypename[:]),
		IgnoresOwners: fs.Flags&unix.MNT_IGNORE_OWNERSHIP != 0,
		RootFS:        fs.Flags&unix.MNT_ROOTFS != 0,
		Device:        uint64(st.Dev),
		UID:           st.Uid,
		IsDir:         st.Mode&unix.S_IFMT == unix.S_IFDIR,
	}, nil
}
