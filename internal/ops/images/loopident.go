package images

import (
	"os"
	"path/filepath"

	"github.com/billet-dev/billet/internal/loopdev"
)

// fileIdentity is the device and inode of the file info describes, as a loop over it holds them.
func fileIdentity(info os.FileInfo) (loopFile, bool) {
	dev, ino, ok := loopdev.FileOf(info)

	return loopFile{dev: dev, ino: ino}, ok
}

// devDir is where the kernel's device nodes are.
const devDir = "/dev"

// readLoopBacking asks the loop device name, under devDir, which file it backs, by the file's
// device and inode as the kernel holds them, through loopdev, billet's one reader (#1845): a path
// would be the attacher's spelling, through its own mounts, and a pool host's refresh unit sees
// its staging through a bind mount the prelude's pull does not (#1577). A device that backs
// nothing answers false; one the kernel is tearing down is an error wrapping ENXIO.
func readLoopBacking(name string) (loopFile, bool, error) {
	s, attached, err := loopdev.Read(filepath.Join(devDir, name))
	if err != nil || !attached {
		return loopFile{}, false, err
	}

	return loopFile{dev: s.Device, ino: s.Inode}, true, nil
}
