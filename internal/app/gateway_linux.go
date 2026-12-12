package app

import (
	"net"
	"syscall"
)

// listening is whether l's socket listens, as the kernel says: systemd's stream socket always does,
// and anything else it could be handed refuses the start. Linux's alone: macOS declares
// SO_ACCEPTCONN and answers it ENOPROTOOPT.
func listening(l *net.UnixListener) bool {
	rc, err := l.SyscallConn()
	if err != nil {
		return false
	}

	var (
		on    int
		opErr error
	)

	if err := rc.Control(func(fd uintptr) {
		on, opErr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_ACCEPTCONN)
	}); err != nil || opErr != nil {
		return false
	}

	return on == 1
}
