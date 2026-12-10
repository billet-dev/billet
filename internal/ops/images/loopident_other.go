//go:build !linux

package images

import (
	"os"
	"syscall"
)

// fileIdentity is the device and inode of the file info describes.
func fileIdentity(info os.FileInfo) (loopFile, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return loopFile{}, false
	}

	return loopFile{dev: uint64(st.Dev), ino: st.Ino}, true
}
