//go:build !linux

package guestmicrovm

import (
	"errors"

	"github.com/junioryono/billet/internal/kmsg"
)

var errNotLinux = errors.New("guestmicrovm: a Lambda MicroVM's guest is Linux")

// KernelSource is the proof's Source, which only a Linux guest has: every read is an
// error, so every proof refuses.
func KernelSource() Source {
	return Source{
		Generation: func() (uint32, error) { return 0, errNotLinux },
		Log:        func() (kmsg.Log, error) { return kmsg.Log{}, errNotLinux },
		CPU:        func() (string, error) { return "", errNotLinux },
	}
}
