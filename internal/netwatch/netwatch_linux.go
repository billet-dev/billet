//go:build linux

package netwatch

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// groups are the rtnetlink multicast groups of an IPv4 address's and route's change: what a node
// refuses its workspaces is read from IPv4's alone, and IPv6's (a router advertisement's refresh among
// them) would only wake it to read nothing new.
const groups = unix.RTMGRP_IPV4_IFADDR | unix.RTMGRP_IPV4_ROUTE

// pollEvery bounds how long a read waits before it looks at ctx again: closing a socket another
// goroutine is reading does not wake it on Linux.
const pollEvery = time.Second

func watch(ctx context.Context, changed func(lost bool)) error {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return fmt.Errorf("netwatch: open a route socket: %w", err)
	}
	defer unix.Close(fd)

	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Groups: groups}); err != nil {
		return fmt.Errorf("netwatch: join the address and route groups: %w", err)
	}

	tv := unix.NsecToTimeval(pollEvery.Nanoseconds())
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		return fmt.Errorf("netwatch: bound the route socket's reads: %w", err)
	}

	return serve(ctx, &socket{fd: fd}, changed)
}

// socket is a route socket's reads.
type socket struct{ fd int }

func (s *socket) read(buf []byte) (int, uint32, error) {
	n, from, err := unix.Recvfrom(s.fd, buf, 0)
	if err != nil {
		return 0, 0, err
	}

	sa, ok := from.(*unix.SockaddrNetlink)
	if !ok {
		return 0, 0, fmt.Errorf("netwatch: a message from %T", from)
	}

	return n, sa.Pid, nil
}

// reader is a route socket's reads: the bytes, and the port of who sent them (0 the kernel's).
type reader interface {
	read(buf []byte) (int, uint32, error)
}

// serve reads notices from r until ctx ends.
//
// ONLY THE KERNEL'S, by its port, 0: a notice another process sent the group says nothing of the
// kernel's tables. A LOST NOTICE IS COULD-NOT-TELL, never nothing: answered as everything changed.
func serve(ctx context.Context, r reader, changed func(lost bool)) error {
	buf := make([]byte, 1<<16)

	for {
		n, from, err := r.read(buf)

		// ITS CONTEXT ENDED, the watch ends whatever its read answered.
		if ctx.Err() != nil {
			return nil
		}

		switch {
		case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.ENOBUFS):
			changed(true)

			continue
		case err != nil:
			return fmt.Errorf("netwatch: read the route socket: %w", err)
		case from != 0:
			continue
		}

		if notices(buf[:n]) {
			changed(false)
		}
	}
}

// notices says whether msgs, one read of the route socket, hold a change of an address or a route.
// Messages that do not parse are a change, read again by the caller, never nothing.
func notices(msgs []byte) bool {
	parsed, err := syscall.ParseNetlinkMessage(msgs)
	if err != nil || (len(parsed) == 0 && len(msgs) > 0) {
		return true
	}

	for i := range parsed {
		switch parsed[i].Header.Type {
		case unix.RTM_NEWADDR, unix.RTM_DELADDR, unix.RTM_NEWROUTE, unix.RTM_DELROUTE:
			return true
		}
	}

	return false
}
