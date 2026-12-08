//go:build linux && arm64

package guestmicrovm

import "golang.org/x/sys/unix"

// auditArch is the architecture a call must be of; arm64 has no second ABI to refuse.
const (
	auditArch = unix.AUDIT_ARCH_AARCH64
	x32Bit    = 0
)
