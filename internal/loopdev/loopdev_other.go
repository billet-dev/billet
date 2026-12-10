//go:build !linux

package loopdev

import "errors"

// errNotLinux is every read where there are no loop devices.
var errNotLinux = errors.New("loopdev: loop devices are Linux's")

// Read has no loop devices to read where there is no Linux.
func Read(string) (Status, bool, error) { return Status{}, false, errNotLinux }

// Backing has no loop devices to read where there is no Linux.
func Backing(string) (string, bool, error) { return "", false, errNotLinux }

// DetachIf has no loop devices to let go where there is no Linux.
func DetachIf(string, func(Status) bool) (bool, error) { return false, errNotLinux }

// DetachIfOver has no loop devices to let go where there is no Linux.
func DetachIfOver(string, string) (bool, error) { return false, errNotLinux }
