//go:build linux

package netwatch

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

// message is one netlink message of type with no body.
func message(typ uint16) []byte {
	b := make([]byte, unix.NLMSG_HDRLEN)
	binary.NativeEndian.PutUint32(b[0:4], uint32(len(b)))
	binary.NativeEndian.PutUint16(b[4:6], typ)

	return b
}

// scripted answers each read in turn, then ends with err.
type scripted struct {
	reads []read
	err   error
}

type read struct {
	msg  []byte
	from uint32
	err  error
}

func (s *scripted) read(buf []byte) (int, uint32, error) {
	if len(s.reads) == 0 {
		return 0, 0, s.err
	}

	r := s.reads[0]
	s.reads = s.reads[1:]

	if r.err != nil {
		return 0, 0, r.err
	}

	return copy(buf, r.msg), r.from, nil
}

// A CHANGE THE KERNEL SAYS IS SAID, AND A LOST NOTICE AS LOST (#1467): an address's or a route's
// notice from the kernel is a change, a link's is not, another process's says nothing of the
// kernel's tables, a read that timed out or was interrupted is asked again, an overrun is a notice
// lost, which its caller reads everything again for, and a batch that does not parse is a change.
func TestTheKernelsChangesAreSaidAndALostNoticeAsLost(t *testing.T) {
	t.Parallel()

	end := errors.New("the socket closed")
	r := &scripted{reads: []read{
		{msg: message(unix.RTM_NEWADDR)},
		{msg: message(unix.RTM_NEWLINK)},
		{msg: message(unix.RTM_DELROUTE), from: 4242},
		{err: unix.EAGAIN},
		{err: unix.EINTR},
		{msg: message(unix.RTM_DELROUTE)},
		{err: unix.ENOBUFS},
		{msg: []byte{1, 2, 3}},
	}, err: end}

	var said []bool

	err := serve(t.Context(), r, func(lost bool) { said = append(said, lost) })
	if !errors.Is(err, end) {
		t.Fatalf("serve = %v, want the socket's end", err)
	}

	if want := []bool{false, false, true, false}; !slices.Equal(said, want) {
		t.Fatalf("said %v, want an address, a route, a lost notice and an unparsed batch: %v", said, want)
	}
}

// ITS CONTEXT ENDED, IT ENDS QUIETLY, whatever its last read answered.
func TestAWatchEndsWithItsContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	r := &scripted{reads: []read{{msg: message(unix.RTM_NEWADDR)}}, err: errors.New("the socket closed")}

	cancel()

	if err := serve(ctx, r, func(bool) { t.Error("a change was said after the context ended") }); err != nil {
		t.Fatalf("serve after its context ended = %v, want nil", err)
	}
}

// A REAL ROUTE SOCKET JOINS ITS GROUPS where the process may open one, and its watch ends with its
// context.
func TestARealWatchOpensAndEnds(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- Watch(ctx, func(bool) {}) }()

	cancel()

	if err := <-done; err != nil {
		t.Fatalf("Watch = %v, want nil once its context ended", err)
	}
}
