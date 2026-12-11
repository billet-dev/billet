package server

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// A REPOSITORY'S CLOSED PULL REQUESTS, FOR ITS NODES (#1733). A node asks which of a ref-scoped
// tier's repository's pull requests closed, and retires the caches their merge refs published;
// the plane answers from GitHub's list, read at most once a repository every closedPullsFresh,
// one read at a time, a page at a time only while the installation's budget is above its
// reserve, and back off an installation that refused it.
const (
	// ClosedPullsWindow is how far back a repository's closed pull requests are listed: a
	// pull request's caches are used by its jobs before it closes, and a cache unused for the
	// node's eviction age (seven days) goes by age, so a key still held belongs to a pull
	// request closed within it; a day more for the clock.
	ClosedPullsWindow = 8 * 24 * time.Hour
	// closedPullsFresh is how long a repository's list answers before it is read again.
	closedPullsFresh = 15 * time.Minute
	// closedPullsPages bounds one read's pages: a list cut there still names closed pull
	// requests, and the next read starts from the newest again.
	closedPullsPages = 4
	// closedPullsRefusedWait is how long a repository GitHub refused the list waits: an App
	// without pull_requests: read stays without it until an operator grants it.
	closedPullsRefusedWait = time.Hour
	// closedPullsThrottledWait is how long a repository GitHub throttled waits.
	closedPullsThrottledWait = 15 * time.Minute
)

// PullRequestEvidence lists a repository's closed pull requests; internal/scaleset implements
// it over the App's REST client.
type PullRequestEvidence interface {
	ClosedPullRequestsSince(ctx context.Context, owner, repository string, since time.Time, pages int,
		proceed func() bool) (ClosedPullRequests, error)
}

// ClosedPullRequests is what GitHub listed of a repository's pull requests closed since a time:
// their numbers, when GitHub was asked, and whether the list reached the time.
type ClosedPullRequests struct {
	Numbers []int64
	AsOf    time.Time
	Whole   bool
}

var (
	// ErrPullRequestsRefused is GitHub refusing this installation the list: an App without
	// pull_requests: read, or a repository it does not reach.
	ErrPullRequestsRefused = errors.New("GitHub refused this deployment's App the repository's pull requests; " +
		"a closed pull request's caches are retired only once the App holds pull_requests: read")
	// ErrPullRequestsThrottled is GitHub throttling the installation.
	ErrPullRequestsThrottled = errors.New("GitHub throttled this deployment's App")
	// ErrPullRequestsReserved is the installation's budget down to the reserve a scheduler
	// needs, before anything was read.
	ErrPullRequestsReserved = errors.New("the App's REST budget is down to its reserve for the hour")
)

// ClosedPulls is the plane's memory of each repository's closed pull requests.
type ClosedPulls struct {
	mu      sync.Mutex
	entries map[string]*closedPullsEntry
	now     func() time.Time
}

type closedPullsEntry struct {
	answer ClosedPullRequests
	err    error
	// until is when the entry is read again.
	until time.Time
	// reading is closed when the read in flight ends; nil when none is.
	reading chan struct{}
}

// NewClosedPulls is an empty memory on now, time.Now when nil.
func NewClosedPulls(now func() time.Time) *ClosedPulls {
	if now == nil {
		now = time.Now
	}

	return &ClosedPulls{entries: map[string]*closedPullsEntry{}, now: now}
}

// Closed answers a repository's pull requests closed within ClosedPullsWindow, from memory while
// it is fresh, or read through evidence, whose installation's budget headroom tells, a read at a
// time a repository. A read that stopped at the reserve names what it read, not whole; one that
// read nothing is ErrPullRequestsReserved, and remembered for nothing.
func (c *ClosedPulls) Closed(ctx context.Context, evidence PullRequestEvidence, headroom RESTHeadroom,
	owner, repository string,
) (ClosedPullRequests, error) {
	key := strings.ToLower(owner + "/" + repository)

	for {
		c.mu.Lock()

		e, ok := c.entries[key]
		if !ok {
			e = &closedPullsEntry{}
			c.entries[key] = e
		}

		now := c.now()

		switch {
		case e.reading != nil:
			wait := e.reading
			c.mu.Unlock()

			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return ClosedPullRequests{}, ctx.Err()
			}
		case now.Before(e.until):
			answer, err := e.answer, e.err
			c.mu.Unlock()

			return answer, err
		}

		e.reading = make(chan struct{})
		c.mu.Unlock()

		answer, wait, err := c.read(ctx, evidence, headroom, owner, repository, now)

		c.mu.Lock()
		e.answer, e.err, e.until = answer, err, now.Add(wait)
		close(e.reading)
		e.reading = nil
		c.mu.Unlock()

		return answer, err
	}
}

// read lists the repository's closed pull requests once, answering how long the answer stands.
func (c *ClosedPulls) read(ctx context.Context, evidence PullRequestEvidence, headroom RESTHeadroom,
	owner, repository string, now time.Time,
) (ClosedPullRequests, time.Duration, error) {
	reserved := false
	proceed := func() bool {
		reserved = headroom != nil && InReserve(headroom, c.now())

		return !reserved
	}

	answer, err := evidence.ClosedPullRequestsSince(ctx, owner, repository, now.Add(-ClosedPullsWindow),
		closedPullsPages, proceed)

	switch {
	case errors.Is(err, ErrPullRequestsRefused):
		return ClosedPullRequests{}, closedPullsRefusedWait, err
	case errors.Is(err, ErrPullRequestsThrottled):
		return ClosedPullRequests{}, closedPullsThrottledWait, err
	case err != nil:
		// COULD NOT TELL, AND NOT REMEMBERED: the next ask reads again.
		return ClosedPullRequests{}, 0, err
	case reserved && len(answer.Numbers) == 0 && !answer.Whole:
		return ClosedPullRequests{}, 0, ErrPullRequestsReserved
	}

	return answer, closedPullsFresh, nil
}
