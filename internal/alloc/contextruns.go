package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// SessionEgressKept is how long a session's measured address is kept once it ended, as long as a
// keep-alive's runs are, so a context's runs show an address and an answer for the same span. A
// session that wrote its context's READY version keeps its address as long as that version is
// the context's: it is the context's last address.
const SessionEgressKept = keepAliveRunsKept

// MaxContextRuns is the most runs one page of a context's runs answers.
const MaxContextRuns = 200

// ContextRunPlace is where a page of a context's runs starts: before the run created at At with
// the id ID, in their order of creation, newest first. The zero place is the newest run's.
type ContextRunPlace struct {
	At time.Time
	ID string
}

// ContextRuns is a page of one application's context's runs (#1565), at most limit of them from
// before after, newest first, and the place the next page starts from when there may be more.
// ANOTHER APPLICATION'S CONTEXT HAS NO RUNS, and a deleted context's runs are its application's
// still: the API reads the context before it reads its runs.
func (a *Allocator) ContextRuns(ctx context.Context, applicationID, contextID string, after ContextRunPlace,
	limit int,
) ([]browser.ContextRun, *ContextRunPlace, error) {
	if limit < 1 || limit > MaxContextRuns {
		return nil, nil, fmt.Errorf("alloc: a page of a context's runs is 1 to %d of them, not %d", MaxContextRuns,
			limit)
	}

	if !edgeSessionID.MatchString(applicationID) || !edgeSessionID.MatchString(contextID) {
		return nil, nil, ErrBrowserContextNotFound
	}

	// THE FIRST PAGE IS BEFORE A PLACE AFTER EVERY RUN: a time no stamp reaches.
	beforeAt, beforeID := "9999-12-31T23:59:59.999999999Z", ""
	if !after.At.IsZero() {
		beforeAt, beforeID = ts(after.At), after.ID
	}

	var rows []ledgerdb.ListBrowserContextRunsRow

	if err := a.db.View(ctx, func(q querier) error {
		var err error

		rows, err = state.ReadQueries(q).ListBrowserContextRuns(ctx, ledgerdb.ListBrowserContextRunsParams{
			ContextID: contextID, ApplicationID: applicationID, BeforeAt: beforeAt, BeforeID: beforeID,
			MaxRows: int64(limit) + 1,
		})

		return err
	}); err != nil {
		return nil, nil, fmt.Errorf("alloc: read context %s's runs: %w", contextID, err)
	}

	// ONE MORE THAN THE PAGE WAS READ, so a next place is answered only where there is a run after.
	var next *ContextRunPlace
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		next = &ContextRunPlace{At: parseStamp(last.CreatedAt), ID: last.ID}
	}

	kept := a.now().Add(-SessionEgressKept)
	out := make([]browser.ContextRun, 0, len(rows))

	for i := range rows {
		run, err := contextRunFrom(&rows[i], kept)
		if err != nil {
			return nil, nil, err
		}

		out = append(out, run)
	}

	return out, next, nil
}

// contextRunFrom is r as a run, its address judged forgotten for a run that ended before kept.
func contextRunFrom(r *ledgerdb.ListBrowserContextRunsRow, kept time.Time) (browser.ContextRun, error) {
	run := browser.ContextRun{SessionID: r.ID, State: browser.State(r.State), KeepAlive: r.KeepAliveRun != "",
		Reason: browser.ReleaseReason(r.ReleaseReason), CreatedAt: parseStamp(r.CreatedAt),
		StartedAt: parseStamp(r.StartedAt), EndedAt: endedStamp(r.EndedAt)}

	switch {
	case r.Probed == 1 && r.EgressAddress != "":
		addr, err := netip.ParseAddr(r.EgressAddress)
		if err != nil {
			return run, fmt.Errorf("alloc: session %s's egress address %q does not read: %w", r.ID, r.EgressAddress, err)
		}

		run.Egress, run.Address, run.MeasuredAt = browser.EgressMeasured, addr.String(), parseStamp(r.EgressMeasuredAt)
	case r.Probed == 1:
		run.Egress = browser.EgressUnmeasured
	// NO ROW FOR A RUN THAT ENDED PAST THE ADDRESS'S KEEPING is could-not-tell: it may have been
	// measured and forgotten.
	case !run.EndedAt.IsZero() && run.EndedAt.Before(kept):
		run.Egress = browser.EgressNotKept
	default:
		run.Egress = browser.EgressNotProbed
	}

	switch {
	case r.KeepAliveRun == "":
		run.SignIn = browser.RunSignInNotProbed
	case r.RunKept == 0:
		run.SignIn = browser.RunSignInNotKept
	case r.Answer == "":
		run.SignIn = browser.RunSignInPending
	default:
		answer := browser.SignIn(r.Answer)
		reason := browser.RunReason(r.Reason)

		// A WORD BILLET DID NOT WRITE is the ledger's fault, never an answer.
		if answer == "" || !answer.Valid() || !reason.Valid() {
			return run, fmt.Errorf("alloc: keep-alive run %s's answer %q (%q) is not one billet writes", r.KeepAliveRun,
				r.Answer, r.Reason)
		}

		run.SignIn, run.SignInReason = browser.RunSignIn(answer), reason
	}

	return run, nil
}

// contextEgressTx is the context's last address: the address measured of the session that wrote
// its READY version, its zero value for a context with none.
func contextEgressTx(ctx context.Context, q state.ReadOps, ready *browser.Version) (browser.ContextEgress, error) {
	if ready == nil {
		return browser.ContextEgress{}, nil
	}

	out := browser.ContextEgress{Session: ready.SessionID, Egress: browser.EgressNotProbed}

	rows, err := q.ReadBrowserSessionEgress(ctx, ready.SessionID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("alloc: read the egress of session %s, which saved its context: %w", ready.SessionID, err)
	}

	switch {
	case len(rows) == 1 && rows[0].Address != "":
		addr, err := netip.ParseAddr(rows[0].Address)
		if err != nil {
			return out, fmt.Errorf("alloc: session %s's egress address %q does not read: %w", ready.SessionID,
				rows[0].Address, err)
		}

		out.Egress, out.Address, out.MeasuredAt = browser.EgressMeasured, addr.String(), parseStamp(rows[0].MeasuredAt)
	case len(rows) == 1:
		out.Egress = browser.EgressUnmeasured
	}

	return out, nil
}

// ForgetSessionEgressBefore forgets the measured addresses of sessions that ended before before, a
// batch at a time, never one younger than SessionEgressKept and never a READY version's writer's.
func (a *Allocator) ForgetSessionEgressBefore(ctx context.Context, before time.Time) (int64, error) {
	if before.After(a.now().Add(-SessionEgressKept)) {
		return 0, fmt.Errorf("alloc: a session's egress address is kept %s after it ends; refusing to forget what "+
			"is younger", SessionEgressKept)
	}

	var forgot int64

	for ctx.Err() == nil {
		var n int64

		if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
			var err error

			n, err = state.WriteQueries(tx).ForgetBrowserSessionEgressBefore(ctx,
				ledgerdb.ForgetBrowserSessionEgressBeforeParams{Before: ts(before), MaxRows: auditForgetBatch})

			return err
		}); err != nil {
			return forgot, fmt.Errorf("alloc: forget sessions' egress addresses before %s: %w", ts(before), err)
		}

		forgot += n

		if n == 0 {
			break
		}
	}

	return forgot, ctx.Err()
}
