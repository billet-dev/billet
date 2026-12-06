package egress

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"syscall"
	"time"
)

// Reading a dump from rtnetlink (#1472): one reader for the host's addresses and its routes, a
// socket of its own, a deadline on every receive, and a cursor that accounts for every byte. What it
// cannot read whole is could-not-tell, never a dump with something left out.

const (
	// nlDumpBound bounds the wait for the kernel's answers to a dump, its tries included, every receive's
	// deadline counted from one start: a socket that never answers holds a sweep no longer than this. It
	// does not bound the kernel's building of a dump under its routing lock (see nlDump).
	nlDumpBound = 5 * time.Second
	// nlReceiveSize is one receive's buffer: the kernel writes a dump in pieces of at most 32 KiB, and a
	// receive larger than this is refused as truncated, never read in part.
	nlReceiveSize = 1 << 16
	// nlmFDumpIntr marks a message of a dump the kernel's tables changed under (NLM_F_DUMP_INTR).
	nlmFDumpIntr = 0x10
	// nlDumpSeq is the one request a socket of this reader's carries.
	nlDumpSeq = 1
	// nlaTypeMask is an attribute's type without its nested and byte-order flags.
	nlaTypeMask = 0x3fff
)

// errDumpChanged is a dump the kernel's tables changed under (NLM_F_DUMP_INTR), which nlDump asks again.
var errDumpChanged = errors.New("changed while they were read")

// nlDumpTries is how many times in all a dump is asked when the kernel's tables change under it, within one bound: a
// host with many guests' links reads its addresses in several pieces, and a neighbour's launch between
// two of them would otherwise refuse a start.
const nlDumpTries = 3

// nlMessage is one message of a dump, its body its own.
type nlMessage struct {
	kind  uint16
	flags uint16
	data  []byte
}

// nlAttr is one attribute, its type without flags.
type nlAttr struct {
	kind  uint16
	value []byte
}

// dumpReader reads one dump's receives, each whole: what names the dump in its errors.
type dumpReader struct {
	what     string
	seq, pid uint32
	msgs     []nlMessage
	done     bool
}

// read takes one receive. Every message in it is the request's (its sequence and port), fits what is
// left, and is followed only by its padding; a dump the kernel's tables changed under, one it refused,
// overran or ended with an error, and anything after its end within its receive, are refused. A later
// receive is never read once the end is: receiveDump stops there.
func (d *dumpReader) read(b []byte) error {
	for len(b) > 0 {
		if d.done {
			return fmt.Errorf("egress: the list of %s goes on past its end", d.what)
		}

		if len(b) < syscall.NLMSG_HDRLEN {
			return fmt.Errorf("egress: the list of %s holds a message shorter than its header", d.what)
		}

		n := int(binary.NativeEndian.Uint32(b[0:4]))
		kind := binary.NativeEndian.Uint16(b[4:6])
		flags := binary.NativeEndian.Uint16(b[6:8])

		if n < syscall.NLMSG_HDRLEN || n > len(b) {
			return fmt.Errorf("egress: the list of %s holds a message that does not fit it", d.what)
		}

		if binary.NativeEndian.Uint32(b[8:12]) != d.seq || binary.NativeEndian.Uint32(b[12:16]) != d.pid {
			return fmt.Errorf("egress: the list of %s holds a message of another request", d.what)
		}

		if flags&nlmFDumpIntr != 0 {
			return fmt.Errorf("egress: %s %w", d.what, errDumpChanged)
		}

		body := b[syscall.NLMSG_HDRLEN:n]

		switch kind {
		case syscall.NLMSG_DONE:
			// ITS STATUS IS THE DUMP'S: the kernel ends a failed dump with a negative errno here.
			if len(body) < 4 || int32(binary.NativeEndian.Uint32(body[:4])) != 0 {
				return fmt.Errorf("egress: the kernel ended its list of %s with an error", d.what)
			}

			d.done = true
		case syscall.NLMSG_ERROR:
			return fmt.Errorf("egress: the kernel refused to list %s", d.what)
		case syscall.NLMSG_OVERRUN:
			return fmt.Errorf("egress: the list of %s overran", d.what)
		default:
			d.msgs = append(d.msgs, nlMessage{kind: kind, flags: flags, data: slices.Clone(body)})
		}

		// ITS PADDING, AND NOTHING ELSE: the last message of a receive may end it unpadded.
		next := align4(n)
		if next > len(b) {
			if n != len(b) {
				return fmt.Errorf("egress: the list of %s holds a message whose padding does not fit", d.what)
			}

			next = n
		}

		b = b[next:]
	}

	return nil
}

// nlAttrs reads every attribute of b, each fitting what is left and followed only by its padding.
func nlAttrs(b []byte) ([]nlAttr, error) {
	var out []nlAttr

	for len(b) > 0 {
		if len(b) < syscall.SizeofRtAttr {
			return nil, errors.New("egress: an attribute shorter than its header")
		}

		n := int(binary.NativeEndian.Uint16(b[0:2]))
		if n < syscall.SizeofRtAttr || n > len(b) {
			return nil, errors.New("egress: an attribute that does not fit its message")
		}

		out = append(out, nlAttr{kind: binary.NativeEndian.Uint16(b[2:4]) & nlaTypeMask, value: b[syscall.SizeofRtAttr:n]})

		next := align4(n)
		if next > len(b) {
			if n != len(b) {
				return nil, errors.New("egress: an attribute whose padding does not fit its message")
			}

			next = n
		}

		b = b[next:]
	}

	return out, nil
}

// nlDump asks rtnetlink for one dump of kind in family and reads it whole, waiting at most nlDumpBound
// for the kernel's answers; a dump the kernel's tables changed under is asked again, on a socket of its
// own, up to nlDumpTries times within that bound. What names it in its errors.
//
// THE BOUND IS ON THE WAIT FOR AN ANSWER, never on the kernel's building of one: a kernel that builds
// a dump under its routing lock (an IPv4 address or route dump before Linux 6.9, by its source; 7.0
// measured without it, 2026-12-06) holds a dump for as long as that lock is held, as Go's own read did.
func nlDump(kind uint16, family uint8, what string) ([]nlMessage, error) {
	return retryChanged(time.Now().Add(nlDumpBound), func(deadline time.Time) ([]nlMessage, error) {
		return nlDumpOnce(kind, family, what, deadline)
	})
}

// retryChanged runs dump until it answers anything but a dump the kernel's tables changed under, at
// most nlDumpTries times and never past deadline.
func retryChanged(deadline time.Time, dump func(time.Time) ([]nlMessage, error)) ([]nlMessage, error) {
	var err error

	for range nlDumpTries {
		if !time.Now().Before(deadline) {
			break
		}

		var msgs []nlMessage
		if msgs, err = dump(deadline); !errors.Is(err, errDumpChanged) {
			return msgs, err
		}
	}

	if err == nil {
		err = errors.New("egress: no time was left to read a dump")
	}

	return nil, err
}

// nlDumpOnce asks for one dump over a socket of its own and reads it whole by deadline.
func nlDumpOnce(kind uint16, family uint8, what string, deadline time.Time) ([]nlMessage, error) {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, syscall.NETLINK_ROUTE)
	if err != nil {
		return nil, fmt.Errorf("egress: open a socket to read %s: %w", what, err)
	}

	defer syscall.Close(fd)

	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return nil, fmt.Errorf("egress: bind a socket to read %s: %w", what, err)
	}

	sa, err := syscall.Getsockname(fd)
	if err != nil {
		return nil, fmt.Errorf("egress: read the socket that reads %s: %w", what, err)
	}

	local, ok := sa.(*syscall.SockaddrNetlink)
	if !ok {
		return nil, fmt.Errorf("egress: the socket that reads %s is not a netlink socket", what)
	}

	req := make([]byte, syscall.NLMSG_HDRLEN+syscall.SizeofRtGenmsg)
	binary.NativeEndian.PutUint32(req[0:4], uint32(len(req)))
	binary.NativeEndian.PutUint16(req[4:6], kind)
	binary.NativeEndian.PutUint16(req[6:8], syscall.NLM_F_REQUEST|syscall.NLM_F_DUMP)
	binary.NativeEndian.PutUint32(req[8:12], nlDumpSeq)
	req[syscall.NLMSG_HDRLEN] = family

	if err := syscall.Sendto(fd, req, 0, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return nil, fmt.Errorf("egress: ask for %s: %w", what, err)
	}

	d := &dumpReader{what: what, seq: nlDumpSeq, pid: local.Pid}
	if err := receiveDump(fd, d, deadline, nlReceiveSize, true); err != nil {
		return nil, err
	}

	return d.msgs, nil
}

// receiveDump reads fd's receives into d until its dump ends or deadline passes, each receive at most
// size bytes and, where kernel says so, only from the kernel. A receive larger than size is refused,
// never read in part.
func receiveDump(fd int, d *dumpReader, deadline time.Time, size int, kernel bool) error {
	buf := make([]byte, size)

	for !d.done {
		left := time.Until(deadline)
		if left <= 0 {
			return fmt.Errorf("egress: %s were not read within %s", d.what, nlDumpBound)
		}

		tv := syscall.NsecToTimeval(left.Nanoseconds())
		if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv); err != nil {
			return fmt.Errorf("egress: bound the read of %s: %w", d.what, err)
		}

		n, from, err := syscall.Recvfrom(fd, buf, syscall.MSG_TRUNC)

		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EAGAIN), errors.Is(err, syscall.EWOULDBLOCK):
			return fmt.Errorf("egress: %s were not read within %s", d.what, nlDumpBound)
		case err != nil:
			return fmt.Errorf("egress: read %s: %w", d.what, err)
		case n > len(buf):
			return fmt.Errorf("egress: a piece of the list of %s of %d bytes, larger than the %d read", d.what, n,
				len(buf))
		}

		if kernel {
			if src, ok := from.(*syscall.SockaddrNetlink); !ok || src.Pid != 0 {
				return fmt.Errorf("egress: a piece of the list of %s not from the kernel", d.what)
			}
		}

		if err := d.read(buf[:n]); err != nil {
			return err
		}
	}

	return nil
}
