//go:build linux && (amd64 || arm64)

package thinpool

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// blkDiscard is BLKDISCARD, _IO(0x12, 119), on amd64 and arm64: discard the byte range
// its argument names, a pair of offset and length, of the block device it is asked of.
const blkDiscard = 0x1277

// openDiscard opens path for a discard, requiring the descriptor to be the block device
// want (major:minor), and holds it: the device a discard through it reaches is the one
// proved, whatever the path names by then, and held open device-mapper refuses to remove
// it (#1502).
func openDiscard(path, want string) (DiscardHandle, error) {
	f, err := openForDiscard(path, want)
	if err != nil {
		return nil, err
	}

	return deviceHandle{f: f, path: path}, nil
}

// deviceHandle is a block device held open for a discard.
type deviceHandle struct {
	f    *os.File
	path string
}

func (h deviceHandle) Discard(offset, length int64) error {
	return discardOpened(h.f, h.path, offset, length)
}

func (h deviceHandle) Close() error { return h.f.Close() }

// openForDiscard opens path and requires the open descriptor to be the block device want
// (major:minor), the one a discard through it reaches whatever the path names by then. An
// open descriptor also keeps device-mapper from removing the device (#1502).
func openForDiscard(path, want string) (*os.File, error) {
	// NONBLOCKING, so no FIFO at the path holds the volumes' lock; the type is
	// checked on the descriptor after.
	f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("thinpool: open %s to discard its blocks: %w", path, err)
	}

	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		_ = f.Close()

		return nil, fmt.Errorf("thinpool: read the device %s opened: %w", path, err)
	}

	if st.Mode&syscall.S_IFMT != syscall.S_IFBLK {
		_ = f.Close()

		return nil, fmt.Errorf("thinpool: %s opened no block device, so nothing is discarded", path)
	}

	if got := numberOf(st.Rdev); got != want {
		_ = f.Close()

		return nil, fmt.Errorf("thinpool: %s opened device %s, not %s, so nothing is discarded", path, got, want)
	}

	return f, nil
}

// discardOpened discards length bytes from offset of the block device f is open on.
func discardOpened(f *os.File, path string, offset, length int64) error {
	span := [2]uint64{uint64(offset), uint64(length)}

	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), blkDiscard, uintptr(unsafe.Pointer(&span[0])))
	if errno != 0 {
		return fmt.Errorf("thinpool: discard %d bytes of %s from %d: %w", length, path, offset, errno)
	}

	return nil
}
