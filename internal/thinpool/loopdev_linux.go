//go:build linux

package thinpool

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// loopGetStatus64 is LOOP_GET_STATUS64, and loopInfo64Size the size of the kernel's struct
// loop_info64, whose third field, lo_rdevice, is the backing file's device number.
const (
	loopGetStatus64 = 0x4C05
	loopInfo64Size  = 232
)

// kernelLoopBacking answers the device number (`MAJOR:MINOR`) of the file the loop loop is
// backed by, from LOOP_GET_STATUS64's lo_rdevice, and false for a loop backed by nothing.
// The kernel's backing_file is a path, printed relative to whoever reads it: a loop attached
// in a mount namespace that has since ended (a node process's, at its restart) reads
// `/dm-<n>`, not `/dev/dm-<n>` (#1719, measured on ubuntu-01, 2026-12-09), so the device
// number is what names its backing.
func kernelLoopBacking(loop string) (string, bool, error) {
	f, err := os.OpenFile("/dev/"+loop, os.O_RDONLY|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENXIO) {
		// BEING TORN DOWN: its last close or its deletion refuses an open.
		return "", false, fmt.Errorf("%w: open %s: %w", errLoopSettling, loop, err)
	}

	if err != nil {
		return "", false, fmt.Errorf("thinpool: open %s: %w", loop, err)
	}

	defer func() { _ = f.Close() }()

	var info [loopInfo64Size]byte

	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), loopGetStatus64, uintptr(unsafe.Pointer(&info[0])))

	switch {
	case errors.Is(errno, syscall.ENXIO):
		return "", false, nil
	case errno != 0:
		return "", false, fmt.Errorf("thinpool: read %s's status: %w", loop, errno)
	}

	rdev := binary.NativeEndian.Uint64(info[16:24])

	return decodeDev(rdev), true, nil
}

// decodeDev is the kernel's new_encode_dev, read back: the major in bits 8 to 19, the minor
// in bits 0 to 7 and 20 up.
func decodeDev(dev uint64) string {
	major := (dev & 0xfff00) >> 8
	minor := (dev & 0xff) | ((dev >> 12) & 0xfff00)

	return fmt.Sprintf("%d:%d", major, minor)
}
