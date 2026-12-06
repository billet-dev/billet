//go:build linux

package images

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// fileIdentity is the device and inode of the file info describes.
func fileIdentity(info os.FileInfo) (loopFile, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return loopFile{}, false
	}

	return loopFile{dev: st.Dev, ino: st.Ino}, true
}

// devDir is where the kernel's device nodes are.
const devDir = "/dev"

// readLoopBacking asks the loop device name, under devDir, which file it backs, by the
// file's device and inode as the kernel holds them: a path would be the attacher's
// spelling, through its own mounts, and a pool host's refresh unit sees its staging
// through a bind mount the prelude's pull does not (#1577). A device that backs nothing
// answers ENXIO.
func readLoopBacking(name string) (loopFile, bool, error) {
	f, err := os.OpenFile(filepath.Join(devDir, name), os.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return loopFile{}, false, err
	}
	defer func() { _ = f.Close() }()
	info, err := unix.IoctlLoopGetStatus64(int(f.Fd()))
	if errors.Is(err, unix.ENXIO) {
		return loopFile{}, false, nil
	}
	if err != nil {
		return loopFile{}, false, err
	}

	return loopFile{dev: info.Device, ino: info.Inode}, true, nil
}
