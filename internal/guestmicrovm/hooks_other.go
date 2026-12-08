//go:build !linux

package guestmicrovm

// processes is the guest's processes, which only a Linux guest has.
func processes() ([]int, error) { return nil, errNotLinux }

// mixIntoPool is the kernel's pool, which only a Linux guest has.
func mixIntoPool([]byte) error { return errNotLinux }

// drawKernel is the kernel's getrandom, which only a Linux guest has.
func drawKernel([]byte) error { return errNotLinux }
