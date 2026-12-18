//go:build darwin

package tart

import (
	"errors"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// readStoreVolume reads what dir's volume says of itself, by statfs and stat.
// storeSubdirs are the store's own directories the proof reads, tart's three and billet's.
var storeSubdirs = []string{"vms", "cache", "tmp", storeStateDir}

func readStoreVolume(dir string) (storeVolume, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		return storeVolume{}, err
	}

	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return storeVolume{}, err
	}

	v := storeVolume{
		Mount:         unix.ByteSliceToString(fs.Mntonname[:]),
		FSType:        unix.ByteSliceToString(fs.Fstypename[:]),
		IgnoresOwners: fs.Flags&unix.MNT_IGNORE_OWNERSHIP != 0,
		RootFS:        fs.Flags&unix.MNT_ROOTFS != 0,
		Device:        uint64(st.Dev),
		Inode:         st.Ino,
		UID:           st.Uid,
		IsDir:         st.Mode&unix.S_IFMT == unix.S_IFDIR,
	}

	// THE STORE'S OWN DIRECTORIES, by lstat, where they exist: a link or a mount there is refused by the judge.
	for _, name := range storeSubdirs {
		var sub unix.Stat_t

		switch err := unix.Lstat(filepath.Join(dir, name), &sub); {
		case errors.Is(err, unix.ENOENT):
			continue
		case err != nil:
			return storeVolume{}, err
		}

		v.Subdirs = append(v.Subdirs, storeSubdir{Name: name, Device: uint64(sub.Dev), Inode: sub.Ino,
			IsDir: sub.Mode&unix.S_IFMT == unix.S_IFDIR, IsLink: sub.Mode&unix.S_IFMT == unix.S_IFLNK})
	}

	return v, nil
}
