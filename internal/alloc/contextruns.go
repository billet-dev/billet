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

	var (
		rows []ledgerdb.ListBrowserContextRunsRow
		// saver is the session that wrote the context's READY version, whose address is never
		// forgotten while it is: no row for it is a probe never made, never one forgotten.
		saver string
	)

	if err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		var err error

		rows, err = q.ListBrowserContextRuns(ctx, ledgerdb.ListBrowserContextRunsParams{
			ContextID: contextID, ApplicationID: applicationID, BeforeAt: beforeAt, BeforeID: beforeID,
			MaxRows: int64(limit) + 1,
		})
		if err != nil {
			return err
		}

		c, err := q.ReadBrowserContext(ctx, contextID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		case c.ReadyVersion == "":
			return nil
		}

		v, err := q.ReadBrowserContextVersion(ctx, c.ReadyVersion)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		// ONLY ITS OWN VERSION'S WRITER, as the retention keeps it: another context's version's
		// writer's address is forgotten on its own, and no row for it says nothing.
		if v.ContextID == contextID {
			saver = v.SessionID
		}

		return nil
	}); err != nil {
		return nil, nil, fmt.Errorf("alloc: read context %s's runs: %w", contextID, err)
	}

	// ONE MORE THAN THE PAGE WAS READ, so a next place is answered only where there is a run after.
	var next *ContextRunPlace
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]

		// A PLACE THAT DOES NOT READ AS IT IS WRITTEN would begin the runs again, or hold this one
		// row, and a caller following it would never end.
		at := parseStamp(last.CreatedAt)
		if at.IsZero() || ts(at) != last.CreatedAt {
			return nil, nil, fmt.Errorf("alloc: session %s's creation %q does not read", last.ID, last.CreatedAt)
		}

		next = &ContextRunPlace{At: at, ID: last.ID}
	}

	kept := a.now().Add(-SessionEgressKept)
	out := make([]browser.ContextRun, 0, len(rows))

	for i := range rows {
		out = append(out, contextRunFrom(&rows[i], kept, saver))
	}

	return out, next, nil
}

// contextRunFrom is r as a run, its address judged forgotten for a run that ended before kept,
// unless it is saver, the context's READY version's writer, whose address is never forgotten.
func contextRunFrom(r *ledgerdb.ListBrowserContextRunsRow, kept time.Time, saver string) browser.ContextRun {
	run := browser.ContextRun{SessionID: r.ID, State: browser.State(r.State), KeepAlive: r.KeepAliveRun != "",
		Preference: preferenceRead(r.EgressPreference),
		Reason:     browser.ReleaseReason(r.ReleaseReason), CreatedAt: parseStamp(r.CreatedAt),
		StartedAt: parseStamp(r.StartedAt), EndedAt: endedStamp(r.EndedAt)}

	switch {
	case r.Probed == 1 && r.EgressAddress != "":
		run.Egress, run.Address, run.MeasuredAt = egressRead(r.EgressAddress, r.EgressMeasuredAt)
	case r.Probed == 1:
		run.Egress = browser.EgressUnmeasured
	// NO ROW FOR A RUN THAT ENDED PAST THE ADDRESS'S KEEPING is could-not-tell: it may have been
	// measured and forgotten. Not the context's saver's, which is never forgotten.
	case !run.EndedAt.IsZero() && run.EndedAt.Before(kept) && r.ID != saver:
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

		// A WORD BILLET DID NOT WRITE is unreadable, never an answer, and fails nothing else.
		if answer == "" || !answer.Valid() || !reason.Valid() {
			run.SignIn = browser.RunSignInUnreadable

			break
		}

		run.SignIn, run.SignInReason = browser.RunSignIn(answer), reason
	}

	return run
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
		out.Egress, out.Address, out.MeasuredAt = egressRead(rows[0].Address, rows[0].MeasuredAt)
	case len(rows) == 1:
		out.Egress = browser.EgressUnmeasured
	}

	return out, nil
}

// egressRead is a recorded address as a run shows it: measured, or unreadable for one the ledger
// holds that billet did not write, which fails nothing else of its context (its start, its
// keep-alive, its deletion all read its view).
func egressRead(address, measuredAt string) (browser.EgressState, string, time.Time) {
	// netip READS AN IPv4 ADDRESS IN ONE SPELLING ALONE, the one billet writes.
	addr, err := netip.ParseAddr(address)
	if err != nil || !addr.Is4() {
		return browser.EgressUnreadable, "", time.Time{}
	}

	return browser.EgressMeasured, address, parseStamp(measuredAt)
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

// lastAddressHostsTx is the hosts whose most recently measured address is context contextID's
// last address (#1565), and whether it has one: none for a session with nothing to prefer (no
// context, no READY version, or a saver whose address is not known). An empty set is a last
// address no host is at now.
func lastAddressHostsTx(ctx context.Context, q state.ReadOps, contextID string) (map[string]bool, bool, error) {
	if contextID == "" {
		return nil, false, nil
	}

	c, err := q.ReadBrowserContext(ctx, contextID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("alloc: read browser context %s: %w", contextID, err)
	case c.ReadyVersion == "":
		return nil, false, nil
	}

	v, err := q.ReadBrowserContextVersion(ctx, c.ReadyVersion)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("alloc: read browser context %s's ready version: %w", contextID, err)
	case v.ContextID != contextID:
		return nil, false, nil
	}

	// ONE DEFINITION OF THE LAST ADDRESS, the one the context's read shows.
	last, err := contextEgressTx(ctx, q, &browser.Version{SessionID: v.SessionID})
	if err != nil {
		return nil, false, err
	}

	if last.Egress != browser.EgressMeasured {
		return nil, false, nil
	}

	nodes, err := q.ListNodesAtEgress(ctx, last.Address)
	if err != nil {
		return nil, false, fmt.Errorf("alloc: read the hosts at %s: %w", last.Address, err)
	}

	out := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		out[n] = true
	}

	return out, true, nil
}

// preferenceRead is a recorded preference as a run shows it, unreadable for a word billet did not
// write.
func preferenceRead(word string) browser.EgressPreference {
	if p := browser.EgressPreference(word); p.Valid() {
		return p
	}

	return browser.PreferenceUnreadable
}

// preferenceOf is what became of a last address whose hosts are at, a session placed on node; has
// says there was one.
func preferenceOf(at map[string]bool, has bool, node string) browser.EgressPreference {
	switch {
	case !has:
		return browser.PreferenceNone
	case at[node]:
		return browser.PreferenceAtLastAddress
	case len(at) == 0:
		return browser.PreferenceNoHostAtLastAddress
	default:
		return browser.PreferenceLastAddressUnavailable
	}
}
