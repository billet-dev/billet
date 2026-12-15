package alloc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// THE RE-LOGIN REPORT (#1565): an application's keep-alive runs answered within a window, each
// against its context's previous answered run, read from what parts 1 to 3 record of every run. It
// correlates an address's change with a sign-out and proves no cause.

// MaxReloginWindow is the longest window a report covers: as long as a run's address and a
// keep-alive's answer are kept, so a run the window holds still has both.
const MaxReloginWindow = SessionEgressKept

// MaxRelogins bounds the changed-address re-logins a report lists, newest first.
const MaxRelogins = 50

// reloginPage is how many keep-alive runs a report reads at a time, and maxReloginRunsRead how many
// in all: a report past it is could-not-tell, never read short in silence.
const (
	reloginPage        = 500
	maxReloginRunsRead = 400 * reloginPage
)

// ErrReloginWindow is a report asked of a window that is not one to MaxReloginWindow long.
var ErrReloginWindow = errors.New("alloc: a re-login report's window is up to the time a run's address is kept")

// ErrReloginTooManyRuns is a report whose application's keep-alives ran more often, within what is
// kept, than one report reads: could-not-tell.
var ErrReloginTooManyRuns = errors.New("alloc: the application's keep-alives ran more often than a re-login report " +
	"reads")

// ReloginReport is application applicationID's report over the window ending now and window long:
// its standing contexts' keep-alive runs answered in it, each counted by its class against its
// context's previous answered run, which may lie before the window, as long as it is kept.
func (a *Allocator) ReloginReport(ctx context.Context, applicationID string, window time.Duration,
) (browser.ReloginReport, error) {
	return a.reloginReport(ctx, applicationID, window, reloginPage, maxReloginRunsRead)
}

// reloginReport is ReloginReport reading page runs at a time and at most most.
func (a *Allocator) reloginReport(ctx context.Context, applicationID string, window time.Duration, page, most int,
) (browser.ReloginReport, error) {
	if window <= 0 || window > MaxReloginWindow {
		return browser.ReloginReport{}, fmt.Errorf("%w: %s", ErrReloginWindow, window)
	}

	if !edgeSessionID.MatchString(applicationID) {
		return browser.ReloginReport{}, ErrApplicationNotFound
	}

	app, err := a.Application(ctx, applicationID)
	if err != nil {
		return browser.ReloginReport{}, err
	}

	if !app.Stands() {
		return browser.ReloginReport{}, ErrApplicationRemoved
	}

	now := a.now()
	classify := newReloginClassifier(now.Add(-window), now)

	// FROM WHAT IS KEPT, MEASURED FROM NOW: a run older is pruned when the keep-alive or the egress
	// retention next runs, so reading it would let a prune change an answer.
	afterAt, afterID := ts(now.Add(-SessionEgressKept)), ""

	for read := 0; ; {
		var rows []ledgerdb.ListApplicationKeepAliveAnswersRow

		if err := a.db.View(ctx, func(q querier) error {
			var err error

			rows, err = state.ReadQueries(q).ListApplicationKeepAliveAnswers(ctx,
				ledgerdb.ListApplicationKeepAliveAnswersParams{ApplicationID: applicationID, AfterAt: afterAt,
					AfterID: afterID, MaxRows: int64(page)})

			return err
		}); err != nil {
			return browser.ReloginReport{}, fmt.Errorf("alloc: read application %s's keep-alive runs: %w",
				applicationID, err)
		}

		// PAST THE BOUND ONLY BY A RUN READ: exactly as many as it reads is answered.
		if read+len(rows) > most {
			return browser.ReloginReport{}, fmt.Errorf("%w: more than %d", ErrReloginTooManyRuns, most)
		}

		for i := range rows {
			classify.add(reloginRunFrom(&rows[i]))
		}

		read += len(rows)

		if len(rows) < page {
			return classify.report(), nil
		}

		afterAt, afterID = rows[len(rows)-1].CreatedAt, rows[len(rows)-1].ID
	}
}

// reloginRun is one keep-alive run as a report reads it.
type reloginRun struct {
	ContextID, ExternalID, SessionID string
	At                               time.Time
	// SignIn is its answer, or a word not answered (pending, unreadable), which is not counted.
	SignIn browser.RunSignIn
	// Address is its measured address, empty where it was not measured.
	Address string
}

// reloginRunFrom is row as a report reads it: an answer billet did not write, or an address, is
// read as none, never as a word.
func reloginRunFrom(row *ledgerdb.ListApplicationKeepAliveAnswersRow) reloginRun {
	run := reloginRun{ContextID: row.ContextID, ExternalID: row.ExternalID, SessionID: row.SessionID,
		At: parseStamp(row.CreatedAt), SignIn: browser.RunSignInPending}

	if row.Answer != "" {
		run.SignIn = browser.RunSignInUnreadable

		if answer, reason := browser.SignIn(row.Answer), browser.RunReason(row.Reason); answer.Valid() &&
			reason.Valid() {
			run.SignIn = browser.RunSignIn(answer)
		}
	}

	if row.Probed == 1 && row.EgressAddress != "" {
		if egress, addr, _ := egressRead(row.EgressAddress, row.EgressMeasuredAt); egress == browser.EgressMeasured {
			run.Address = addr
		}
	}

	return run
}

// reloginClassifier counts runs, given oldest first, in [since, until) by their class: a run is
// compared with its context's previous answered run, and comparable only where both were measured,
// so an answered run whose address is unknown leaves the next one not comparable rather than
// compared with an address from before it.
type reloginClassifier struct {
	since, until time.Time
	// last is each context's previous answered run's address, empty where it was not measured.
	last     map[string]string
	counts   map[browser.ReloginClass]*browser.ReloginCount
	relogins []browser.Relogin
	more     bool
}

func newReloginClassifier(since, until time.Time) *reloginClassifier {
	c := &reloginClassifier{since: since, until: until, last: map[string]string{},
		counts: map[browser.ReloginClass]*browser.ReloginCount{}}
	for _, class := range browser.ReloginClasses() {
		c.counts[class] = &browser.ReloginCount{Class: class}
	}

	return c
}

// add counts run, the next of its context's in their order.
func (c *reloginClassifier) add(run reloginRun) {
	if !run.SignIn.Probed() {
		return
	}

	last := c.last[run.ContextID]
	c.last[run.ContextID] = run.Address

	class := browser.ReloginNotComparable

	switch {
	case run.Address == "" || last == "":
	case run.Address == last:
		class = browser.ReloginSameAddress
	default:
		class = browser.ReloginChangedAddress
	}

	if run.At.Before(c.since) || !run.At.Before(c.until) {
		return
	}

	count := c.counts[class]

	switch run.SignIn {
	case browser.RunSignedIn:
		count.Answered++
	case browser.RunSignedOut:
		count.Answered++
		count.SignedOut++
	default:
		count.Unknown++
	}

	if class != browser.ReloginChangedAddress || run.SignIn != browser.RunSignedOut {
		return
	}

	// THE NEWEST MaxRelogins, runs coming oldest first.
	c.relogins = append(c.relogins, browser.Relogin{ContextID: run.ContextID, ExternalID: run.ExternalID,
		SessionID: run.SessionID, At: run.At, From: last, To: run.Address})
	if len(c.relogins) > MaxRelogins {
		c.relogins, c.more = slices.Delete(c.relogins, 0, 1), true
	}
}

// report is what was counted, the re-logins newest first.
func (c *reloginClassifier) report() browser.ReloginReport {
	out := browser.ReloginReport{Since: c.since, Until: c.until, More: c.more,
		Relogins: slices.Clone(c.relogins)}
	slices.Reverse(out.Relogins)

	for _, class := range browser.ReloginClasses() {
		out.Counts = append(out.Counts, *c.counts[class])
	}

	return out
}
