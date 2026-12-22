package deadline

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"syscall"
	"testing"
	"time"
)

// toldLate is a context whose deadline is at deadline and which has not been told so yet, as a
// deadline's context stands between the time and its timer's goroutine.
type toldLate struct {
	context.Context
	deadline time.Time
}

func (c toldLate) Deadline() (time.Time, bool) { return c.deadline, true }

// THE BOUND IS JUDGED BY ITS TIME AS WELL AS BY THE CONTEXT (#2342): a deadline not after now has
// passed whatever the context says yet; one after now has not; and a context's own end is its own.
func TestPassedJudgesTheBoundByItsTimeToo(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	if err := Passed(toldLate{t.Context(), now}, now); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a deadline at now its context was not told of: %v, want the deadline", err)
	}

	if err := Passed(toldLate{t.Context(), now.Add(time.Nanosecond)}, now); err != nil {
		t.Errorf("a deadline after now: %v, want none", err)
	}

	if err := Passed(t.Context(), now); err != nil {
		t.Errorf("no deadline: %v, want none", err)
	}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	if err := Passed(cancelled, now); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled context: %v, want its cancellation", err)
	}

	// A STOP THE CONTEXT ALREADY SAYS IS A STOP, though its deadline's time has passed too.
	if err := Passed(toldLate{cancelled, now.Add(-time.Second)}, now); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled context whose deadline also passed: %v, want its cancellation", err)
	}
}

// A DEADLINE IS A TIMEOUT IN THE TWO FORMS GO SAYS ONE IN, AND NOTHING ELSE IS (#2342): the poller's,
// which matches no context error, and a context's, which net's errTimeout matches; never an errno
// that answers Timeout() true (a lock another holder has, a connect the kernel gave up on), nor a
// resolver's or a handshake's own word.
func TestTimeoutIsADeadlineAndNothingElse(t *testing.T) {
	t.Parallel()

	if errors.Is(os.ErrDeadlineExceeded, context.DeadlineExceeded) {
		t.Fatal("the poller's deadline now matches a context's; the case below proves nothing")
	}

	if !syscall.EWOULDBLOCK.Timeout() {
		t.Fatal("EWOULDBLOCK no longer answers Timeout() true; the cases below prove nothing")
	}

	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"the poller's":                 {&net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}, true},
		"a context's":                  {fmt.Errorf("dial: %w", context.DeadlineExceeded), true},
		"a lock another holder has":    {&fs.PathError{Op: "flock", Path: "/x", Err: syscall.EWOULDBLOCK}, false},
		"a connect the kernel gave up": {&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ETIMEDOUT)}, false},
		"a resolver's timeout":         {&net.DNSError{Err: "i/o timeout", Name: "x", IsTimeout: true}, false},
		"a cancellation":               {context.Canceled, false},
		"anything else":                {errors.New("connection refused"), false},
		"none":                         {nil, false},
	} {
		if got := Timeout(tc.err); got != tc.want {
			t.Errorf("%s: Timeout = %v, want %v", name, got, tc.want)
		}
	}
}
