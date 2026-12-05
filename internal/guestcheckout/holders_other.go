//go:build !linux

package guestcheckout

import "context"

// HomeHolders finds and ends the processes holding the owner's home, on Linux alone.
type HomeHolders struct {
	Target string
	Proc   string
}

// List refuses: only a Linux guest is suspended.
func (HomeHolders) List(context.Context) ([]Holder, error) { return nil, errNotLinux }

// End refuses: only a Linux guest is suspended.
func (HomeHolders) End(context.Context, []Holder) error { return errNotLinux }
