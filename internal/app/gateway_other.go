//go:build !linux

package app

import "net"

// listening is never true off Linux: socket activation is systemd's, and a socket handed this way
// anywhere else refuses the start.
func listening(*net.UnixListener) bool { return false }
