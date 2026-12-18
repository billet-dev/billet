//go:build darwin || linux

package tart

import (
	"errors"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// storeSubdirs are the store's own directories the proof reads, tart's three and billet's.
var storeSubdirs = []string{"vms", "cache", "tmp", storeStateDir}

// readStoreIdentity reads what names a store on its volume, by stat: its device and inode, its owner, and its own
// directories by lstat where they exist. It is the whole of what an unconfigured store is held to (#1460), and
// what a configured one's volume reading adds its mount to.
func readStoreIdentity(dir string) (storeVolume, error) {
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return storeVolume{}, err
	}

	v := storeVolume{
		Device: deviceOf(&st),
		Inode:  st.Ino,
		UID:    st.Uid,
		IsDir:  st.Mode&unix.S_IFMT == unix.S_IFDIR,
	}

	for _, name := range storeSubdirs {
		var sub unix.Stat_t

		switch err := unix.Lstat(filepath.Join(dir, name), &sub); {
		case errors.Is(err, unix.ENOENT):
			continue
		case err != nil:
			return storeVolume{}, err
		}

		v.Subdirs = append(v.Subdirs, storeSubdir{Name: name, Device: deviceOf(&sub), Inode: sub.Ino,
			IsDir: sub.Mode&unix.S_IFMT == unix.S_IFDIR, IsLink: sub.Mode&unix.S_IFMT == unix.S_IFLNK})
	}

	return v, nil
}
