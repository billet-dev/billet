//go:build linux

package loopdev

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Backing answers the device number (`MAJOR:MINOR`) of the block device the loop at path is
// backed by, from LOOP_GET_STATUS64's lo_rdevice: NoBacking for a loop over a regular file, and
// false for a loop backed by nothing. A loop being torn down is ErrSettling.
func Backing(path string) (string, bool, error) {
	f, err := open(path)
	if err != nil {
		return "", false, err
	}

	defer func() { _ = f.Close() }()

	return status(f, path)
}

// DetachIfOver lets go of the loop at path only if it is backed by the device dev
// (`MAJOR:MINOR`), on the descriptor its status was read from (LOOP_CLR_FD): while that
// descriptor is held the loop's binding cannot change, so a number freed and taken by another
// attach between the read and the detach is never let go. It answers whether it was asked to
// let go: false for a loop over another device or over nothing. A loop still held open by
// another (a VMM) is let go at its last close, as `losetup -d`'s is.
func DetachIfOver(path, dev string) (bool, error) {
	f, err := open(path)
	if err != nil {
		return false, err
	}

	defer func() { _ = f.Close() }()

	backing, bound, err := status(f, path)
	if err != nil || !bound || backing != dev {
		return false, err
	}

	if err := unix.IoctlSetInt(int(f.Fd()), unix.LOOP_CLR_FD, 0); err != nil {
		if errors.Is(err, unix.ENXIO) {
			// LET GO BETWEEN THE READ AND THE DETACH, by an autoclear's last close.
			return false, nil
		}

		return false, fmt.Errorf("loopdev: detach %s: %w", path, err)
	}

	return true, nil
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

// status is LOOP_GET_STATUS64 on f: the backing's device number, and false for a loop bound to
// nothing.
func status(f *os.File, path string) (string, bool, error) {
	info, err := unix.IoctlLoopGetStatus64(int(f.Fd()))

	switch {
	case errors.Is(err, unix.ENXIO):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("loopdev: read %s's status: %w", path, err)
	}

	return decodeDev(info.Rdevice), true, nil
}
