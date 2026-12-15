package alloc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// THE RE-LOGIN REPORT (#1565): an application's keep-alive runs answered within a window, each
// against its context's previous answered run with a measured address, read from what parts 1
// to 3 record of every run. It correlates an address's change with a sign-out and proves no
// cause.

// MaxReloginWindow is the longest window a report covers: as long as a run's address and a
// keep-alive's answer are kept, so a run the window holds still has both.
const MaxReloginWindow = SessionEgressKept

// MaxRelogins bounds the changed-address re-logins a report lists, newest first.
const MaxRelogins = 50

// maxReloginRunsRead bounds the runs a report reads of one context, back to its window's start
// less what is kept, a page at a time; a context with more is said, never read short in silence.
const maxReloginRunsRead = 50 * MaxContextRuns

// ErrReloginWindow is a report asked of a window that is not one to MaxReloginWindow long.
var ErrReloginWindow = errors.New("alloc: a re-login report's window is up to the time a run's address is kept")

// ErrReloginTooManyRuns is a report one of whose contexts started more runs within what it reads
// than it reads of one context.
var ErrReloginTooManyRuns = errors.New("alloc: a context started more runs than a re-login report reads")

// ReloginReport is application applicationID's report over the window ending now and window
// long: its contexts' keep-alive runs answered in it, counted by their class against each
// context's previous measured answered run, which may lie before the window, within what is
// kept.
func (a *Allocator) ReloginReport(ctx context.Context, applicationID string, window time.Duration,
) (browser.ReloginReport, error) {
	if window <= 0 || window > MaxReloginWindow {
		return browser.ReloginReport{}, fmt.Errorf("%w: %s", ErrReloginWindow, window)
	}

	if !edgeSessionID.MatchString(applicationID) {
		return browser.ReloginReport{}, ErrApplicationNotFound
	}

	now := a.now()
	since := now.Add(-window)
	floor := since.Add(-SessionEgressKept)

	var contexts []ledgerdb.ListApplicationBrowserContextsRow

	if err := a.db.View(ctx, func(q querier) error {
		var err error

		contexts, err = state.ReadQueries(q).ListApplicationBrowserContexts(ctx, applicationID)

		return err
	}); err != nil {
		return browser.ReloginReport{}, fmt.Errorf("alloc: list application %s's contexts: %w", applicationID, err)
	}

	runs := make([]contextRuns, 0, len(contexts))

	for _, c := range contexts {
		read, err := a.runsSince(ctx, applicationID, c.ID, floor)
		if err != nil {
			return browser.ReloginReport{}, err
		}

		runs = append(runs, contextRuns{ID: c.ID, ExternalID: c.ExternalID, Runs: read})
	}

	return reloginReportOf(runs, since, now), nil
}

// runsSince is context contextID's runs created at or after floor, newest first.
func (a *Allocator) runsSince(ctx context.Context, applicationID, contextID string, floor time.Time,
) ([]browser.ContextRun, error) {
	var (
		out   []browser.ContextRun
		place ContextRunPlace
	)

	for {
		page, next, err := a.ContextRuns(ctx, applicationID, contextID, place, MaxContextRuns)

		switch {
		// GONE SINCE IT WAS LISTED: a context deleted meanwhile has nothing to report.
		case errors.Is(err, ErrBrowserContextNotFound):
			return nil, nil
		case err != nil:
			return nil, err
		}

		for i := range page {
			if page[i].CreatedAt.Before(floor) {
				return out, nil
			}

			out = append(out, page[i])
		}

		if next == nil {
			return out, nil
		}

		if len(out) >= maxReloginRunsRead {
			return nil, fmt.Errorf("%w: context %s", ErrReloginTooManyRuns, contextID)
		}

		place = *next
	}
}

// contextRuns is one context's runs, newest first.
type contextRuns struct {
	ID, ExternalID string
	Runs           []browser.ContextRun
}

// reloginReportOf counts each context's keep-alive runs answered in [since, until) by their class,
// walking each context's runs oldest first: a run is compared with the last answered run before
// it whose address was measured, which may lie before since.
func reloginReportOf(contexts []contextRuns, since, until time.Time) browser.ReloginReport {
	counts := map[browser.ReloginClass]*browser.ReloginCount{}
	for _, class := range browser.ReloginClasses() {
		counts[class] = &browser.ReloginCount{Class: class}
	}

	var relogins []browser.Relogin

	for _, c := range contexts {
		var last string

		for i := len(c.Runs) - 1; i >= 0; i-- {
			// ONLY A KEEP-ALIVE'S RUN IS PROBED (contextRunFrom says any other not_probed), so only
			// its answers are counted.
			run := &c.Runs[i]
			if !run.SignIn.Probed() {
				continue
			}

			measured := run.Egress == browser.EgressMeasured

			class := browser.ReloginNotComparable

			switch {
			case !measured || last == "":
			case run.Address == last:
				class = browser.ReloginSameAddress
			default:
				class = browser.ReloginChangedAddress
			}

			if !run.CreatedAt.Before(since) && run.CreatedAt.Before(until) {
				count := counts[class]

				switch run.SignIn {
				case browser.RunSignedIn:
					count.Answered++
				case browser.RunSignedOut:
					count.Answered++
					count.SignedOut++
				default:
					count.Unknown++
				}

				if class == browser.ReloginChangedAddress && run.SignIn == browser.RunSignedOut {
					relogins = append(relogins, browser.Relogin{ContextID: c.ID, ExternalID: c.ExternalID,
						SessionID: run.SessionID, At: run.CreatedAt, From: last, To: run.Address})
				}
			}

			if measured {
				last = run.Address
			}
		}
	}

	slices.SortFunc(relogins, func(a, b browser.Relogin) int {
		if c := b.At.Compare(a.At); c != 0 {
			return c
		}

		return strings.Compare(b.SessionID, a.SessionID)
	})

	out := browser.ReloginReport{Since: since, Until: until}
	for _, class := range browser.ReloginClasses() {
		out.Counts = append(out.Counts, *counts[class])
	}

	if len(relogins) > MaxRelogins {
		relogins, out.More = relogins[:MaxRelogins], true
	}

	out.Relogins = relogins

	return out
}
