// Package loopdev is billet's one reader of a loop device's backing from the kernel
// (LOOP_GET_STATUS64) and its one way to let go of a loop (LOOP_CLR_FD), on the descriptor that
// read it and only while the loop is still over what its caller proved (#1837, #1845): for the
// root pool's direct loops (internal/thinpool), a job's usage's block stack (internal/usage), an
// EBS device's proof that nothing holds it (internal/store/blockfs), a suspension's scratch
// (internal/provider/firecracker) and an image pull's completion and sweep (internal/ops/images).
// A leaf: the standard library and x/sys.
//
// A LOOP IS NAMED BY WHAT THE KERNEL HOLDS FOR ITS BACKING, NEVER ITS backing_file PATH, which the
// kernel prints relative to whoever reads it and as its attacher spelled it: a loop attached in a
// mount namespace that has since ended reads `/dm-<n>`, not `/dev/dm-<n>` (#1719, measured on
// ubuntu-01, 2026-12-09), and a file seen through a bind mount reads as its attacher's path
// (#1577). A loop over a block device is named by that device's number, and one over a regular
// file by the file's device and inode, as stat(2) gives them.
package loopdev

import (
	"context"
	"errors"
	"fmt"
)

// ErrSettling is a loop the kernel is tearing down (its last close, or its deletion), which an
// open refuses with ENXIO: what it was over cannot be read until it is gone, so it is waited
// out, and past the wait it is could-not-tell, never none.
var ErrSettling = errors.New("loopdev: a loop device is being torn down")

// NoBacking is the device number a loop over a regular file answers: its backing has no device
// of its own, and is named by the filesystem it is on.
const NoBacking = "0:0"

// Status is a bound loop's backing as the kernel holds it, each device number encoded as
// stat(2) encodes one.
type Status struct {
	// RDevice is the backing's own device number when it is a block device (lo_rdevice), 0 for
	// a regular file.
	RDevice uint64
	// Device and Inode are the backing file's filesystem device and inode (lo_device, lo_inode),
	// equal to stat(2)'s st_dev and st_ino of the file however it is reached (measured on
	// billet-testenv, kernel 7.0, 2026-12-06, #1577).
	Device, Inode uint64
}

// Backing is the backing's own device number as `MAJOR:MINOR`, NoBacking for a regular file.
func (s Status) Backing() string { return decodeDev(s.RDevice) }

// IsFile reports whether the loop is over the regular file whose stat(2) st_dev and st_ino are
// dev and ino.
func (s Status) IsFile(dev, ino uint64) bool {
	return s.RDevice == 0 && s.Device == dev && s.Inode == ino
}

// overDevice is DetachIfOver's match: the block device dev, never a regular file, whatever dev
// says.
func overDevice(dev string) func(Status) bool {
	return func(s Status) bool { return s.RDevice != 0 && s.Backing() == dev }
}

// detachOn lets go of a loop through clearFD only once read, its status on the descriptor
// clearFD is issued on, is one match accepts, and answers whether it asked: a loop match
// refuses, one bound to nothing, or one whose status could not be read is never let go.
func detachOn(read func() (Status, bool, error), clearFD func() error, match func(Status) bool) (bool, error) {
	status, bound, err := read()
	if err != nil || !bound || !match(status) {
		return false, err
	}

	if err := clearFD(); err != nil {
		return false, err
	}

	return true, nil
}

// DetachIfWithin is DetachIf waited for at most until ctx ends: the ioctl stats the backing and
// honours no context. Past it the answer is ctx's error, never a loop let go or left; the detach
// goes on alone, and is safe whenever it lands, since it holds the descriptor it read throughout
// and lets go of nothing but the loop match accepted.
func DetachIfWithin(ctx context.Context, path string, match func(Status) bool) (bool, error) {
	type answer struct {
		detached bool
		err      error
	}

	done := make(chan answer, 1)

	go func() {
		detached, err := DetachIf(path, match)
		done <- answer{detached, err}
	}()

	select {
	case a := <-done:
		return a.detached, a.err
	case <-ctx.Done():
		return false, fmt.Errorf("loopdev: detach %s: %w", path, ctx.Err())
	}
}

// decodeDev is the kernel's new_encode_dev, read back: the major in bits 8 to 19, the minor in
// bits 0 to 7 and 20 up.
func decodeDev(dev uint64) string {
	major := (dev & 0xfff00) >> 8
	minor := (dev & 0xff) | ((dev >> 12) & 0xfff00)

	return fmt.Sprintf("%d:%d", major, minor)
}
