// Package deadline says whether an operation was ended by its bound (#2342).
//
// A CONTEXT IS TOLD ITS DEADLINE PASSED ON A GOROUTINE OF ITS OWN, after the time, so a failure at
// the bound can be in hand while ctx.Err() still says nil. Measured in Go 1.26.12 (#2282, #2310):
// net's partialDeadline answers a dial begun past the deadline with errTimeout, and netFD.connect
// puts the deadline on the socket, where the poller can trip it first with os.ErrDeadlineExceeded,
// whose type has no Is method, so errors.Is(err, context.DeadlineExceeded) misses it too. A check
// that reads "the bound ended it" from ctx.Err() alone, or from that match alone, reads a failure at
// the bound as a verdict on what was asked.
package deadline

import (
	"context"
	"errors"
	"net"
	"time"
)

// Passed is ctx's end as of now: its own error where it says one, else context.DeadlineExceeded
// where its deadline is not after now, else nil.
func Passed(ctx context.Context, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if d, ok := ctx.Deadline(); ok && !now.Before(d) {
		return context.DeadlineExceeded
	}

	return nil
}

// Timeout reports whether err is a deadline's, in any of the forms Go says one in: a context's
// deadline, or a net.Error that is a timeout, which a file's or a socket's deadline is
// (os.ErrDeadlineExceeded is a net.Error whose Timeout is true, though it matches no context error).
func Timeout(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	ne, ok := errors.AsType[net.Error](err)

	return ok && ne.Timeout()
}
