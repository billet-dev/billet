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
	"os"
	"time"
)

// Passed is ctx's end as of now: its own error where it says one, else context.DeadlineExceeded
// where its deadline is not after now, else nil. Only this says an operation's own bound ended it.
func Passed(ctx context.Context, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if d, ok := ctx.Deadline(); ok && !now.Before(d) {
		return context.DeadlineExceeded
	}

	return nil
}

// Timeout reports whether Go said err is a deadline's: a context's (net's errTimeout matches it), or
// the poller's on a file or a socket (os.ErrDeadlineExceeded), wherever either is in err's chain.
//
// NOTHING ELSE, though more answers Timeout() true: a syscall.Errno does for EAGAIN, EWOULDBLOCK
// and ETIMEDOUT (a lock another holder has, a connect the kernel gave up on), and a resolver or a
// TLS handshake says its own. And A DEADLINE, NOT THIS OPERATION'S BOUND: a deadline the code set on
// a socket itself gives the same error, which only Passed tells apart.
func Timeout(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded)
}
