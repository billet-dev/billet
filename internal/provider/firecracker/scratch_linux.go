//go:build linux

package firecracker

import (
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// unmountScratch unmounts the scratch mounted at path, never lazily: a mount already gone is
// success only once path is proved no mount point (on its parent's device), and one still
// held fails, asked again.
func unmountScratch(path string) error {
	err := unix.Unmount(path, unix.UMOUNT_NOFOLLOW)

	switch {
	case err == nil, errors.Is(err, unix.ENOENT):
		return nil
	case !errors.Is(err, unix.EINVAL):
		return fmt.Errorf("firecracker: unmount the scratch at %s: %w", path, err)
	}

	// EINVAL IS ALSO A MOUNT POINT unmount would not take: only one on its parent's device is
	// not mounted.
	var here, parent unix.Stat_t
	if err := unix.Lstat(path, &here); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}

		return fmt.Errorf("firecracker: tell whether the scratch at %s is mounted: %w", path, err)
	}

	if err := unix.Lstat(filepath.Dir(path), &parent); err != nil {
		return fmt.Errorf("firecracker: tell whether the scratch at %s is mounted: %w", path, err)
	}

	if here.Dev != parent.Dev {
		return fmt.Errorf("firecracker: the scratch at %s is mounted and would not unmount", path)
	}

	return nil
}
