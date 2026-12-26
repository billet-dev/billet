package server

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// A REPOSITORY'S CLOSED PULL REQUESTS, FOR ITS NODES (#1733). A node asks which of a
// repository's pull requests closed, where a tier caches for it by proof, and retires the
// caches their merge refs published; the plane answers from GitHub's list, read at most once a repository every closedPullsFresh,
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
	// closedPullsPages bounds one read's pages, 360 pull requests: a list cut there still names
	// closed pull requests, and the next read starts from the newest again, so one that never
	// reaches the window leaves the older ones' caches to their age. A busy repository closed
	// 257 in the window (2026-12-24).
	closedPullsPages = 12
	// closedPullsRefusedWait is how long a repository GitHub refused the list waits: an App
	// without pull_requests: read stays without it until an operator grants it.
	closedPullsRefusedWait = time.Hour
	// closedPullsThrottledWait is how long a repository GitHub throttled waits.
	closedPullsThrottledWait = 15 * time.Minute
	// closedPullsFailedWait is how long a read that failed, or stopped at the reserve before its
	// first page, answers before it is read again: every node of a fleet asks at its start.
	closedPullsFailedWait = time.Minute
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
	// read and readErr are what the last read answered, which those waiting on it are given
	// whether or not it is remembered.
	read    ClosedPullRequests
	readErr error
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
// read nothing is ErrPullRequestsReserved, remembered for closedPullsFailedWait.
//
// THE READ IS NO ONE ASKER'S: it runs on a bounded context of its own, so a node that stops
// waiting ends nothing another waits on, and every asker waiting when it ends is answered it.
func (c *ClosedPulls) Closed(ctx context.Context, evidence PullRequestEvidence, headroom RESTHeadroom,
	owner, repository string,
) (ClosedPullRequests, error) {
	key := strings.ToLower(owner + "/" + repository)

	c.mu.Lock()

	e, ok := c.entries[key]
	if !ok {
		e = &closedPullsEntry{}
		c.entries[key] = e
	}

	now := c.now()

	if e.reading == nil && now.Before(e.until) {
		answer, err := e.answer, e.err
		c.mu.Unlock()

		return answer, err
	}

	if e.reading == nil {
		e.reading = make(chan struct{})

		go c.readInto(context.WithoutCancel(ctx), e, evidence, headroom, owner, repository, now)
	}

	done := e.reading
	c.mu.Unlock()

	select {
	case <-done:
	case <-ctx.Done():
		return ClosedPullRequests{}, ctx.Err()
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	return e.read, e.readErr
}

// closedPullsReadBound bounds one read of a repository's list, all its pages.
const closedPullsReadBound = 2 * time.Minute

// readInto reads the repository's list into e, and answers everyone waiting on it.
func (c *ClosedPulls) readInto(ctx context.Context, e *closedPullsEntry, evidence PullRequestEvidence,
	headroom RESTHeadroom, owner, repository string, now time.Time,
) {
	ctx, cancel := context.WithTimeout(ctx, closedPullsReadBound)
	defer cancel()

	// ANSWERED ON EVERY PATH, so nothing waits on a read that is over.
	answer, wait, err := ClosedPullRequests{}, closedPullsFailedWait, errors.New("the read did not finish")
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()

		e.read, e.readErr = answer, err
		// FROM THE READ'S END, or one that took two minutes to fail is forgotten as it is written.
		e.answer, e.err, e.until = answer, err, c.now().Add(wait)
		close(e.reading)
		e.reading = nil
	}()

	answer, wait, err = c.read(ctx, evidence, headroom, owner, repository, now)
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
		// COULD NOT TELL, remembered only briefly.
		return ClosedPullRequests{}, closedPullsFailedWait, err
	case reserved && len(answer.Numbers) == 0 && !answer.Whole:
		return ClosedPullRequests{}, closedPullsFailedWait, ErrPullRequestsReserved
	}

	return answer, closedPullsFresh, nil
}
