package loopdev

import (
	"os"
	"syscall"
)

// FileOf is the device and inode stat(2) gives the file info describes, and false for info
// that carries none. macOS has no loop device to compare them with; a test of what does reads
// them here as on Linux.
func FileOf(info os.FileInfo) (uint64, uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}

	return uint64(st.Dev), st.Ino, true
}
