//go:build linux

package unitpath

import (
	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/regularfile"
)

// openNoLinks opens the directory path beneath the root following no link, as the command does.
func openNoLinks(path string) error {
	root, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}

	defer func() { _ = unix.Close(root) }()

	fd, err := regularfile.OpenNoLinks(root, path, unix.O_PATH|unix.O_DIRECTORY)
	if err != nil {
		return err
	}

	return unix.Close(fd)
}
