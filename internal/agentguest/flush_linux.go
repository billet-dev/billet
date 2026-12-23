package agentguest

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// FlushHome writes back everything the guest's kernel holds of the CephFS home at target
// (syncfs), and answers ErrNoHome where the mount there is not one. It is asked every few
// seconds, so what is mounted is read from the kernel's mount table and never by statfs,
// which asks the cluster's monitors.
//
// IT RETURNS ONLY WHEN THE KERNEL DOES: a home whose cluster stopped answering holds it, and
// the descriptor it opened, until the cluster is back or the client is cut off.
func FlushHome(target string) error {
	parent, name, err := pinParent(target)
	if errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("%w: %s", ErrNoHome, target)
	} else if err != nil {
		return err
	}
	defer func() { _ = unix.Close(parent) }()

	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("%w: %s", ErrNoHome, target)
	} else if err != nil {
		return fmt.Errorf("agentguest: open %s: %w", target, err)
	}
	defer func() { _ = unix.Close(fd) }()

	m, err := mountOf(fd)
	if err != nil {
		return err
	}

	if m.fstype != cephType {
		return fmt.Errorf("%w: %s", ErrNoHome, target)
	}

	if err := unix.Syncfs(fd); err != nil {
		return fmt.Errorf("agentguest: flush the home at %s: %w", target, err)
	}

	return nil
}
