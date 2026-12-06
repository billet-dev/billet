//go:build !linux

package images

import (
	"errors"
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

// readLoopBacking cannot ask a loop device anything off Linux, where billet attaches
// none; backsLoopDevice answers before it is reached.
func readLoopBacking(string) (loopFile, bool, error) {
	return loopFile{}, false, errors.New("loop devices are Linux's")
}
