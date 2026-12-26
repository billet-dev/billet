package server

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// pullLister is a repository's closed list as GitHub answers it, counting reads.
type pullLister struct {
	reads  atomic.Int32
	answer ClosedPullRequests
	err    error
	// pages is how many pages each read asks proceed for before it answers.
	pages int
	// hold, when set, is waited on inside each read.
	hold  chan struct{}
	since time.Time
}

func (l *pullLister) ClosedPullRequestsSince(ctx context.Context, _, _ string, since time.Time, _ int,
	proceed func() bool,
) (ClosedPullRequests, error) {
	l.reads.Add(1)
	l.since = since

	if l.hold != nil {
		select {
		case <-l.hold:
		case <-ctx.Done():
			return ClosedPullRequests{}, ctx.Err()
		}
	}

	for range max(l.pages, 1) {
		if !proceed() {
			return ClosedPullRequests{}, nil
		}
	}

	return l.answer, l.err
}

// headroomOf is an installation's budget as its client last saw it.
type headroomOf struct {
	remaining, limit int64
	reset            time.Time
}

func (h headroomOf) RESTHeadroom() (int64, int64, time.Time, bool) {
	return h.remaining, h.limit, h.reset, h.limit > 0
}

// A REPOSITORY'S CLOSED LIST IS READ ONCE WHILE IT IS FRESH, AND AGAIN ONCE IT IS NOT (#1733),
// over the window a held cache can belong to.
func TestARepositorysClosedListIsReadOnceWhileFresh(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC)
	clock := now
	c := NewClosedPulls(func() time.Time { return clock })
	l := &pullLister{answer: ClosedPullRequests{Numbers: []int64{7}, AsOf: now, Whole: true}}

	for range 3 {
		got, err := c.Closed(t.Context(), l, nil, "Acme", "API")
		if err != nil || !slices.Equal(got.Numbers, []int64{7}) {
			t.Fatalf("Closed = %v, %v", got, err)
		}
	}

	// ONE NAME, HOWEVER IT IS CASED.
	if _, err := c.Closed(t.Context(), l, nil, "acme", "api"); err != nil || l.reads.Load() != 1 {
		t.Fatalf("read %d times while fresh, %v; want once", l.reads.Load(), err)
	}

	if !l.since.Equal(now.Add(-ClosedPullsWindow)) {
		t.Errorf("read since %v, want the window back from %v", l.since, now)
	}

	clock = now.Add(closedPullsFresh)
	if _, err := c.Closed(t.Context(), l, nil, "acme", "api"); err != nil || l.reads.Load() != 2 {
		t.Errorf("read %d times once stale, %v; want again", l.reads.Load(), err)
	}
}

// ONE READ AT A TIME A REPOSITORY (#1733): an ask while one is reading waits for its answer.
func TestOneClosedListReadAtATime(t *testing.T) {
	t.Parallel()

	c := NewClosedPulls(nil)
	l := &pullLister{answer: ClosedPullRequests{Numbers: []int64{3}, Whole: true}, hold: make(chan struct{})}

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			if got, err := c.Closed(t.Context(), l, nil, "acme", "api"); err != nil || !slices.Equal(got.Numbers, []int64{3}) {
				t.Errorf("Closed = %v, %v", got, err)
			}
		})
	}

	// THE FIRST READ IS IN FLIGHT before it is let go.
	for l.reads.Load() == 0 {
		time.Sleep(time.Millisecond)
	}

	close(l.hold)
	wg.Wait()

	if l.reads.Load() != 1 {
		t.Errorf("four asks read %d times, want once", l.reads.Load())
	}
}

// A REFUSED INSTALLATION WAITS AN HOUR, A THROTTLED ONE A QUARTER, AND A FAILURE A MINUTE
// (#1733).
func TestARefusedListWaitsAndAFailedOneIsReadAgain(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		err  error
		wait time.Duration
	}{
		"refused":   {ErrPullRequestsRefused, closedPullsRefusedWait},
		"throttled": {ErrPullRequestsThrottled, closedPullsThrottledWait},
		"failed":    {errors.New("the connection broke"), closedPullsFailedWait},
	} {
		now := time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC)
		clock := now
		pulls := NewClosedPulls(func() time.Time { return clock })
		l := &pullLister{err: c.err}

		if _, err := pulls.Closed(t.Context(), l, nil, "acme", "api"); !errors.Is(err, c.err) {
			t.Fatalf("%s: Closed = %v, want %v", name, err, c.err)
		}

		clock = now.Add(c.wait - time.Second)
		if _, err := pulls.Closed(t.Context(), l, nil, "acme", "api"); !errors.Is(err, c.err) || l.reads.Load() != 1 {
			t.Errorf("%s: within its wait, read %d times, %v; want once, and its answer", name, l.reads.Load(), err)
		}

		clock = now.Add(c.wait)

		if _, err := pulls.Closed(t.Context(), l, nil, "acme", "api"); !errors.Is(err, c.err) || l.reads.Load() != 2 {
			t.Errorf("%s: after its wait, read %d times; want again", name, l.reads.Load())
		}
	}
}

// NOTHING IS READ PAST THE INSTALLATION'S RESERVE (#1733): a read stopped before its first page
// is ErrPullRequestsReserved, and remembered for nothing.
func TestNoClosedListIsReadPastTheReserve(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC)
	pulls := NewClosedPulls(func() time.Time { return now })
	l := &pullLister{answer: ClosedPullRequests{Numbers: []int64{3}, Whole: true}}

	low := headroomOf{remaining: 10, limit: 5000, reset: now.Add(time.Minute)}
	if _, err := pulls.Closed(t.Context(), l, low, "acme", "api"); !errors.Is(err, ErrPullRequestsReserved) {
		t.Fatalf("Closed at the reserve = %v, want ErrPullRequestsReserved", err)
	}

	// REMEMBERED A MINUTE, then read again above the reserve.
	pulls = NewClosedPulls(func() time.Time { return now.Add(closedPullsFailedWait) })
	plenty := headroomOf{remaining: 4000, limit: 5000, reset: now.Add(time.Hour)}
	if got, err := pulls.Closed(t.Context(), l, plenty, "acme", "api"); err != nil || len(got.Numbers) != 1 {
		t.Errorf("Closed above the reserve = %v, %v; want it read", got, err)
	}
}

// A NODE THAT STOPS WAITING ENDS NOTHING ANOTHER WAITS ON (#1733): the asker that began a read gives
// up, and the read goes on and answers the asker still waiting, once.
func TestAnAskerThatStopsWaitingEndsNoOnesRead(t *testing.T) {
	t.Parallel()

	pulls := NewClosedPulls(nil)
	l := &pullLister{answer: ClosedPullRequests{Numbers: []int64{5}, Whole: true}, hold: make(chan struct{})}

	first, cancel := context.WithCancel(t.Context())
	gaveUp := make(chan error, 1)

	go func() {
		_, err := pulls.Closed(first, l, nil, "acme", "api")
		gaveUp <- err
	}()

	for l.reads.Load() == 0 {
		time.Sleep(time.Millisecond)
	}

	waiting := make(chan ClosedPullRequests, 1)

	go func() {
		got, err := pulls.Closed(t.Context(), l, nil, "acme", "api")
		if err != nil {
			t.Errorf("the asker still waiting: %v", err)
		}
		waiting <- got
	}()

	cancel()

	if err := <-gaveUp; !errors.Is(err, context.Canceled) {
		t.Fatalf("the asker that gave up = %v, want its own cancellation", err)
	}

	close(l.hold)

	if got := <-waiting; !slices.Equal(got.Numbers, []int64{5}) || l.reads.Load() != 1 {
		t.Errorf("the asker still waiting got %v after %d reads, want the one read's answer", got.Numbers, l.reads.Load())
	}
}

// A READ THAT TOOK TWO MINUTES TO FAIL IS STILL REMEMBERED AS IT ENDS (#1733), so another node, or
// the same repository's next question, does not have GitHub read it all again at once.
func TestASlowFailedReadIsRemembered(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := NewClosedPulls(nil)
		l := &pullLister{hold: make(chan struct{})}

		for range 2 {
			if _, err := c.Closed(t.Context(), l, nil, "acme", "api"); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Closed = %v, want the read's end", err)
			}
		}

		if got := l.reads.Load(); got != 1 {
			t.Errorf("read %d times, want once", got)
		}
	})
}
