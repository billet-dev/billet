//go:build !linux

package guestbrowser

import "errors"

// Harden refuses: the engine runs in a Linux guest alone.
func Harden(string) error {
	return errors.New("guestbrowser: the browser engine runs only in a Linux guest")
}

// Digest refuses: Chrome's directory is digested in a Linux guest alone.
func Digest(string) (string, error) {
	return "", errors.New("guestbrowser: Chrome's directory is digested only in a Linux guest")
}
