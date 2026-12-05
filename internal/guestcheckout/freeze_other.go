//go:build !linux

package guestcheckout

import "context"

// CgroupFreezer freezes a guest's applications, on Linux alone.
type CgroupFreezer struct {
	Root string
	Kept []string
}

var _ Freezer = (*CgroupFreezer)(nil)

// Freeze refuses: only a Linux guest is suspended.
func (*CgroupFreezer) Freeze(context.Context, []Cgroup, func(Cgroup) error) error { return errNotLinux }

// Thaw refuses: only a Linux guest is suspended.
func (*CgroupFreezer) Thaw(context.Context, Cgroup) error { return errNotLinux }
