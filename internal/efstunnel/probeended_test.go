package efstunnel

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"
)

// untold is a context whose deadline has passed and which has not yet been told so: its Err is
// nil and its Done open, as a deadline's context is for the moment before the goroutine that
// ends it runs (#2310).
type untold struct {
	context.Context

	deadline time.Time
}

func (c untold) Deadline() (time.Time, bool) { return c.deadline, true }
func (untold) Done() <-chan struct{}         { return nil }
func (untold) Err() error                    { return nil }

// A CONTEXT ENDS BY ITS ERROR OR BY ITS DEADLINE'S TIME (#2310): one not yet told its deadline
// passed has ended all the same; one whose deadline is still ahead, or which has none, has not.
func TestAContextEndsByItsErrorOrItsDeadlinesTime(t *testing.T) {
	t.Parallel()

	now := time.Now()

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	for _, tc := range []struct {
		name string
		ctx  context.Context
		want error
	}{
		{name: "cancelled", ctx: cancelled, want: context.Canceled},
		{name: "past its deadline, not yet told", ctx: untold{Context: t.Context(), deadline: now.Add(-time.Millisecond)},
			want: context.DeadlineExceeded},
		{name: "at its deadline, not yet told", ctx: untold{Context: t.Context(), deadline: now},
			want: context.DeadlineExceeded},
		{name: "before its deadline", ctx: untold{Context: t.Context(), deadline: now.Add(time.Hour)}},
		{name: "no deadline", ctx: context.WithoutCancel(t.Context())},
	} {
		if got := ended(tc.ctx, now); !errors.Is(got, tc.want) || (tc.want == nil) != (got == nil) {
			t.Errorf("%s: ended answered %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A PROBE WHOSE CALLER'S DEADLINE HAS PASSED ANSWERS NOTHING, EVEN BEFORE ITS CONTEXT SAYS SO
// (#2310): a dial that carried the deadline down to its socket fails with an i/o timeout the
// moment it passes, before the deadline's own goroutine tells the context, and the probe judges
// its caller's end by the time as well. Steered, not timed: the caller's context is one whose
// deadline has passed and whose Err is nil, and the dial fails at once as that socket's would.
func TestAProbeWhoseCallersDeadlineHasPassedAnswersNothing(t *testing.T) {
	t.Parallel()

	tun, err := New(identity(), []netip.Addr{netip.MustParseAddr("10.2.1.10")},
		WithDialer(func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("dial tcp: i/o timeout")
		}))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = tun.Close() })

	ctx := untold{Context: t.Context(), deadline: time.Now().Add(-time.Millisecond)}

	if got, err := tun.Probe(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a probe whose caller's deadline had passed answered %+v (%v), want its end", got, err)
	}

	// AND A TARGET'S DIAL FAILING PAST THE BOUND IS A TIMEOUT, never unreachable.
	if got := timedOut(ctx, ProbeUnreachable); got != ProbeTimeout {
		t.Errorf("a dial failing past the probe's deadline was judged %q, want %q", got, ProbeTimeout)
	}
}
