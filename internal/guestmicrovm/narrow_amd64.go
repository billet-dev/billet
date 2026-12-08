//go:build linux && amd64

package guestmicrovm

import "golang.org/x/sys/unix"

// auditArch is the architecture a call must be of, and x32Bit the bit that marks a call of
// x86_64's x32 ABI, which the filter refuses whole.
const (
	auditArch = unix.AUDIT_ARCH_X86_64
	x32Bit    = 0x40000000
)
