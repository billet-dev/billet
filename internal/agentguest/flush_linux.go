package agentguest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// flushKernel is what a flush asks of the guest's kernel.
type flushKernel struct {
	// table is the mount table, and mountOf the mount a descriptor is on, by it.
	table   func() ([]byte, error)
	mountOf func(fd int) (mountLine, error)
	syncfs  func(fd int) error
}

// FlushHome writes back everything the guest's kernel holds of the CephFS home at target
// (syncfs), and answers ErrNoHome where the mount there is not one.
//
// WHAT IS MOUNTED IS READ FROM THE MOUNT TABLE BEFORE ANYTHING THERE IS OPENED: a home of
// another kind may hang whatever opens it, and statfs asks a CephFS home's monitors.
//
// IT RETURNS ONLY WHEN THE KERNEL DOES: a home whose cluster stopped answering holds it, and
// the descriptor it opened, until the cluster is back or the client is cut off.
func FlushHome(target string) error {
	return flushHome(target, flushKernel{table: func() ([]byte, error) { return os.ReadFile(mountInfo) },
		mountOf: mountOf, syncfs: unix.Syncfs})
}

func flushHome(target string, k flushKernel) error {
	raw, err := k.table()
	if err != nil {
		return fmt.Errorf("agentguest: read the mount table: %w", err)
	}

	if !cephMountedAt(raw, filepath.Clean(target)) {
		return fmt.Errorf("%w: %s", ErrNoHome, target)
	}

	parent, name, err := pinParent(target)
	if err != nil {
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

	// UNMOUNTED SINCE THE TABLE WAS READ, the descriptor is on the guest's own disk.
	m, err := k.mountOf(fd)
	if err != nil {
		return err
	}

	if m.fstype != cephType {
		return fmt.Errorf("%w: %s", ErrNoHome, target)
	}

	if err := k.syncfs(fd); err != nil {
		return fmt.Errorf("agentguest: flush the home at %s: %w", target, err)
	}

	return nil
}

// CephHomeMounted says a CephFS home is mounted at target, as the mount table says: nothing
// there is opened, so a home whose cluster is gone holds up no asker.
func CephHomeMounted(target string) (bool, error) {
	raw, err := os.ReadFile(mountInfo)
	if err != nil {
		return false, fmt.Errorf("agentguest: read the mount table: %w", err)
	}

	return cephMountedAt(raw, filepath.Clean(target)), nil
}

// cephMountedAt says the last mount the table lists at target is CephFS: a mount over
// another is listed after it.
func cephMountedAt(raw []byte, target string) bool {
	ceph := false

	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[4] != target {
			continue
		}

		_, rest, found := strings.Cut(line, " - ")
		ceph = found && strings.HasPrefix(rest, cephType+" ")
	}

	return ceph
}
