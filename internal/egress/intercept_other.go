//go:build !linux

package egress

import (
	"errors"
	"net"
)

// originalPort cannot be read off Linux, where no redirect is made.
func originalPort(*net.TCPConn) (uint16, error) {
	return 0, errors.New("egress: an intercepted connection's original port is read on Linux alone")
}
