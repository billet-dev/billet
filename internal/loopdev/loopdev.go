// Package loopdev reads a loop device's backing from the kernel and lets go of a loop on the
// descriptor that read it (#1837): the one LOOP_GET_STATUS64 and LOOP_CLR_FD billet issues, for
// the root pool's direct loops (internal/thinpool) and a job's usage's block stack
// (internal/usage). A leaf: the standard library and x/sys.
//
// A LOOP IS NAMED BY ITS BACKING'S DEVICE NUMBER, NEVER ITS backing_file PATH, which the kernel
// prints relative to whoever reads it: a loop attached in a mount namespace that has since ended
// reads `/dm-<n>`, not `/dev/dm-<n>` (#1719, measured on ubuntu-01, 2026-12-09).
package loopdev

import (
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

// detachOn lets go of a loop through clear only once read, its status on the descriptor clear
// is issued on, names it over dev, and answers whether it asked: a loop over another device, over
// nothing, or whose status could not be read is never let go.
func detachOn(read func() (string, bool, error), clear func() error, dev string) (bool, error) {
	backing, bound, err := read()
	if err != nil || !bound || backing != dev {
		return false, err
	}

	if err := clear(); err != nil {
		return false, err
	}

	return true, nil
}

// decodeDev is the kernel's new_encode_dev, read back: the major in bits 8 to 19, the minor in
// bits 0 to 7 and 20 up.
func decodeDev(dev uint64) string {
	major := (dev & 0xfff00) >> 8
	minor := (dev & 0xff) | ((dev >> 12) & 0xfff00)

	return fmt.Sprintf("%d:%d", major, minor)
}
