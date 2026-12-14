package egress

import (
	"encoding/binary"
	"errors"
	"net"
	"syscall"
)

// soOriginalDst is netfilter's SO_ORIGINAL_DST, which answers a redirected IPv4 connection's
// destination before its translation (linux/netfilter_ipv4.h).
const soOriginalDst = 80

// originalPort reads the port c was opened to before its redirect, from its translation.
func originalPort(c *net.TCPConn) (uint16, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}

	var (
		port    uint16
		readErr error
	)

	if err := raw.Control(func(fd uintptr) {
		// A sockaddr_in in the sixteen bytes this answers: its family, then its port in network order.
		var mreq *syscall.IPv6Mreq

		mreq, readErr = syscall.GetsockoptIPv6Mreq(int(fd), syscall.IPPROTO_IP, soOriginalDst)
		if readErr != nil {
			return
		}

		if binary.LittleEndian.Uint16(mreq.Multiaddr[0:2]) != syscall.AF_INET {
			readErr = errors.New("egress: an intercepted connection's original destination is not IPv4")

			return
		}

		port = binary.BigEndian.Uint16(mreq.Multiaddr[2:4])
	}); err != nil {
		return 0, err
	}

	if readErr != nil {
		return 0, readErr
	}

	if port == 0 {
		return 0, errors.New("egress: an intercepted connection names no original port")
	}

	return port, nil
}
