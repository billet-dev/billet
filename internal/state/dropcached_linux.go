package state

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// dropCached asks the kernel to forget what it holds of path in memory, but what is
// not on the disk yet.
func dropCached(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("state: open %s to drop it from memory: %w", path, err)
	}

	defer func() { _ = f.Close() }()

	if err := unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED); err != nil {
		return fmt.Errorf("state: drop %s from memory: %w", path, err)
	}

	return nil
}
