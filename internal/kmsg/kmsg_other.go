//go:build !linux

package kmsg

import (
	"errors"
	"time"
)

// Read has no kernel log to read off Linux.
func Read(time.Duration) (Log, error) {
	return Log{}, errors.New("kmsg: the kernel's log is read only on Linux")
}
