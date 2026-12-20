package deadline

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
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
}

// timeoutErr is a net.Error that says whether it is a timeout.
type timeoutErr bool

func (e timeoutErr) Error() string   { return "net error" }
func (e timeoutErr) Timeout() bool   { return bool(e) }
func (e timeoutErr) Temporary() bool { return false }

// A DEADLINE IS A TIMEOUT IN EVERY FORM GO SAYS ONE IN (#2342): the poller's, which matches no
// context error, a context's, and a net.Error's own word; nothing else is.
func TestTimeoutKnowsEveryFormOfADeadline(t *testing.T) {
	t.Parallel()

	if errors.Is(os.ErrDeadlineExceeded, context.DeadlineExceeded) {
		t.Fatal("the poller's deadline now matches a context's; the case below proves nothing")
	}

	var _ net.Error = timeoutErr(true)

	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"the poller's":            {fmt.Errorf("dial: %w", os.ErrDeadlineExceeded), true},
		"a context's":             {fmt.Errorf("dial: %w", context.DeadlineExceeded), true},
		"a net.Error timeout":     {&net.OpError{Op: "dial", Err: timeoutErr(true)}, true},
		"a net.Error not timeout": {&net.OpError{Op: "dial", Err: timeoutErr(false)}, false},
		"a cancellation":          {context.Canceled, false},
		"anything else":           {errors.New("connection refused"), false},
		"none":                    {nil, false},
	} {
		if got := Timeout(tc.err); got != tc.want {
			t.Errorf("%s: Timeout = %v, want %v", name, got, tc.want)
		}
	}
}
