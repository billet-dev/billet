//go:build linux

package loopdev

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// Read answers the backing of the loop at path, from LOOP_GET_STATUS64, and false for a loop
// bound to nothing. A loop being torn down is ErrSettling, which wraps the open's ENXIO.
func Read(path string) (Status, bool, error) {
	f, err := open(path)
	if err != nil {
		return Status{}, false, err
	}

	defer func() { _ = f.Close() }()

	return status(f, path)
}

// Backing answers the device number (`MAJOR:MINOR`) of the block device the loop at path is
// backed by (lo_rdevice): NoBacking for a loop over a regular file, and false for a loop backed
// by nothing. A loop being torn down is ErrSettling.
func Backing(path string) (string, bool, error) {
	s, bound, err := Read(path)

	return s.Backing(), bound, err
}

// DetachIf lets go of the loop at path only if match accepts its status, on the descriptor that
// status was read from (LOOP_CLR_FD): while that descriptor is held the loop is not torn down,
// its teardown waiting for its last opener, so a number freed and taken by another attach
// between the read and the detach is never let go. (LOOP_CHANGE_FD alone changes a held loop's
// backing, and only a read-only loop's, which billet never makes.) It answers whether it was
// asked to let go: false for a loop match refuses or one bound to nothing. A loop still held
// open by another (a VMM) is let go at its last close, and one held only by this descriptor at
// its close, as `losetup -d`'s is.
func DetachIf(path string, match func(Status) bool) (bool, error) {
	f, err := open(path)
	if err != nil {
		return false, err
	}

	defer func() { _ = f.Close() }()

	return detachOn(func() (Status, bool, error) { return status(f, path) }, func() error {
		if err := unix.IoctlSetInt(int(f.Fd()), unix.LOOP_CLR_FD, 0); err != nil {
			return fmt.Errorf("loopdev: detach %s: %w", path, err)
		}

		return nil
	}, match)
}

// DetachIfOver is DetachIf for a loop over the block device dev (`MAJOR:MINOR`); a loop over a
// regular file is never one, whatever dev says.
func DetachIfOver(path, dev string) (bool, error) { return DetachIf(path, overDevice(dev)) }

// FileOf is the device and inode stat(2) gives the file info describes, as a loop over it holds
// them (Status.IsFile), and false for info that carries none.
func FileOf(info os.FileInfo) (uint64, uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}

	return st.Dev, st.Ino, true
}

// open opens the loop at path for its status, ErrSettling for one the kernel is tearing down.
func open(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_CLOEXEC, 0)

	switch {
	case errors.Is(err, unix.ENXIO):
		return nil, fmt.Errorf("%w: open %s: %w", ErrSettling, path, err)
	case err != nil:
		return nil, fmt.Errorf("loopdev: open %s: %w", path, err)
	}

	return f, nil
}

// status is LOOP_GET_STATUS64 on f, and false for a loop bound to nothing.
func status(f *os.File, path string) (Status, bool, error) {
	info, err := unix.IoctlLoopGetStatus64(int(f.Fd()))

	switch {
	case errors.Is(err, unix.ENXIO):
		return Status{}, false, nil
	case err != nil:
		return Status{}, false, fmt.Errorf("loopdev: read %s's status: %w", path, err)
	}

	return Status{RDevice: info.Rdevice, Device: info.Device, Inode: info.Inode}, true, nil
}
