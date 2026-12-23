package state

import (
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/regularfile"
)

// dropCached asks the kernel to forget what it holds of path in memory, but what is
// not on the disk yet.
func dropCached(path string) error {
	// NEVER A PLAIN OPEN, which a FIFO put at the path would hold for ever with the
	// control plane stopped.
	f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return fmt.Errorf("state: open %s to drop it from memory: %w", path, err)
	}

	defer func() { _ = f.Close() }()

	if err := unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED); err != nil {
		return fmt.Errorf("state: drop %s from memory: %w", path, err)
	}

	return nil
}
