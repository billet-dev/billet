package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/billet-dev/billet/internal/application"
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

// StrictEgressWireVersion is the oldest wire whose node refuses a strict session's start on a probe
// not answered matching (nodeapi.VersionBrowserStrictEgress, #1565, mirrored and held equal by the
// version test): a strict session is placed on no older node.
const StrictEgressWireVersion = 124

// ErrEgressUnavailable is a strict context's session no standing host was last measured at its pin
// for (EgressUnavailable).
var ErrEgressUnavailable = errors.New("alloc: no host is known at the strict context's pin")

// EgressUnavailable is a strict context's session refused at its creation (#1565): no standing host
// was last measured at its pin, so it would run nowhere its pin is. DELETE .../egress clears the pin,
// and the next session pins anew.
type EgressUnavailable struct{ ContextID, Pin string }

func (e *EgressUnavailable) Error() string {
	return fmt.Sprintf("alloc: strict context %s is pinned to %s, and no host is known there now; clear its pin "+
		"(DELETE /api/v1/browser/contexts/%s/egress) to let its next session pin anew", e.ContextID, e.Pin, e.ContextID)
}

func (e *EgressUnavailable) Unwrap() error { return ErrEgressUnavailable }

// strictness is a context's strictness at a session's placement: its pin and the standing hosts last
// measured at it.
type strictness struct {
	strict bool
	pin    string
	at     map[string]bool
}

// admits says whether node may run a session under s: any, for a session not strict or whose
// context has no pin yet; else only a host last measured at its pin.
func (s strictness) admits(node string) bool {
	return !s.strict || s.pin == "" || s.at[node]
}

// strictOfTx is context contextID's strictness, none for no context.
func strictOfTx(ctx context.Context, q state.ReadOps, contextID string) (strictness, error) {
	if contextID == "" {
		return strictness{}, nil
	}

	row, err := q.ReadBrowserContext(ctx, contextID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return strictness{}, nil
	case err != nil:
		return strictness{}, fmt.Errorf("alloc: read browser context %s: %w", contextID, err)
	case row.StrictEgress != 1:
		return strictness{}, nil
	case row.EgressPin == "":
		return strictness{strict: true}, nil
	}

	nodes, err := q.ListNodesAtEgress(ctx, row.EgressPin)
	if err != nil {
		return strictness{}, fmt.Errorf("alloc: read the hosts at %s: %w", row.EgressPin, err)
	}

	at := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		at[n] = true
	}

	return strictness{strict: true, pin: row.EgressPin, at: at}, nil
}

// SetContextStrict makes an application's context strict, or not (#1565), audited with its old pin
// and its new, and answers it as it now stands. Made strict, its pin is its last address when that
// was measured, else empty for its next measured session to set; made not strict, it has none.
// ErrBrowserContextNotFound for none, another application's, or a deleted one.
func (a *Allocator) SetContextStrict(ctx context.Context, applicationID, id string, strict bool, by string,
) (BrowserContextView, error) {
	return a.changeContextEgress(ctx, applicationID, id, by, func(v BrowserContextView) (bool, string) {
		if !strict {
			return false, ""
		}

		if v.Context.Strict {
			return true, v.Context.EgressPin
		}

		if v.Egress != nil && v.Egress.Egress == browser.EgressMeasured {
			return true, v.Egress.Address
		}

		return true, ""
	})
}

// ClearContextEgressPin clears an application's strict context's pin (#1565), audited, so its next
// measured session pins it anew: the one way a strict context moves, its application's, never
// billet's. A context that is not strict has no pin to clear.
func (a *Allocator) ClearContextEgressPin(ctx context.Context, applicationID, id, by string) (BrowserContextView, error) {
	return a.changeContextEgress(ctx, applicationID, id, by, func(v BrowserContextView) (bool, string) {
		return v.Context.Strict, ""
	})
}

// changeContextEgress sets an application's context's strictness and pin to what to answers of it as
// it stands, in one transaction, audited where either changed.
func (a *Allocator) changeContextEgress(ctx context.Context, applicationID, id, by string,
	to func(BrowserContextView) (bool, string),
) (BrowserContextView, error) {
	if !edgeSessionID.MatchString(applicationID) || !edgeSessionID.MatchString(id) {
		return BrowserContextView{}, ErrBrowserContextNotFound
	}

	var out BrowserContextView

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		row, err := q.ReadBrowserContext(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrBrowserContextNotFound
		case err != nil:
			return fmt.Errorf("alloc: read browser context %s: %w", id, err)
		}

		c := contextFrom(&row)
		if c.ApplicationID != applicationID || !c.Stands() {
			return ErrBrowserContextNotFound
		}

		v, err := contextViewTx(ctx, q, c)
		if err != nil {
			return err
		}

		strict, pin := to(v)
		if strict == c.Strict && pin == c.EgressPin {
			out = v

			return nil
		}

		pinnedAt := ""
		if pin != "" {
			pinnedAt = ts(a.now())
		}

		if _, err := q.SetBrowserContextStrict(ctx, ledgerdb.SetBrowserContextStrictParams{
			StrictEgress: boolInt(strict), EgressPin: pin, EgressPinnedAt: pinnedAt, ID: id,
			ApplicationID: applicationID,
		}); err != nil {
			return fmt.Errorf("alloc: set browser context %s's strictness: %w", id, err)
		}

		v.Context.Strict, v.Context.EgressPin, v.Context.EgressPinnedAt = strict, pin, parseStamp(pinnedAt)
		out = v

		// AUDITED WITH ITS OLD PIN AND ITS NEW, both billet's own record of an address.
		return a.auditTx(ctx, q, audit{applicationID: applicationID, kind: application.EventContextEgressChanged,
			subject: application.Subject(application.SubjectContext, id), actor: by,
			detail: fmt.Sprintf("strict %t pin %s -> strict %t pin %s", c.Strict, pinWord(c.EgressPin), strict,
				pinWord(pin))})
	})

	return out, err
}

// pinWord is a pin as the audit says it.
func pinWord(pin string) string {
	if pin == "" {
		return "none"
	}

	return pin
}

// StrictContext is one of an application's strict contexts, by its pin.
type StrictContext struct {
	ID, ExternalID, Pin string
	PinnedAt            time.Time
}

// StrictContexts is an application's standing strict contexts, by their pin.
func (a *Allocator) StrictContexts(ctx context.Context, applicationID string) ([]StrictContext, error) {
	var out []StrictContext

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListStrictBrowserContexts(ctx, applicationID)
		if err != nil {
			return fmt.Errorf("alloc: list application %s's strict contexts: %w", applicationID, err)
		}

		for _, r := range rows {
			out = append(out, StrictContext{ID: r.ID, ExternalID: r.ExternalID, Pin: r.EgressPin,
				PinnedAt: endedStamp(r.EgressPinnedAt)})
		}

		return nil
	})

	return out, err
}

// strictWord is a context's creation's audit detail: "strict" for a strict one, else nothing.
func strictWord(strict bool) string {
	if strict {
		return "strict"
	}

	return ""
}
