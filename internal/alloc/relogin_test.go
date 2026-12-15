package alloc

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/browser"
)

// keepAliveRun is a keep-alive's run created at, answered answer, measured at addr ("" for none).
func keepAliveRun(id string, at time.Time, answer browser.RunSignIn, addr string) browser.ContextRun {
	r := browser.ContextRun{SessionID: id, KeepAlive: true, CreatedAt: at, SignIn: answer,
		Egress: browser.EgressUnmeasured}
	if addr != "" {
		r.Egress, r.Address = browser.EgressMeasured, addr
	}

	return r
}

// newestFirst is runs, given oldest first, as a context's runs are read: newest first.
func newestFirst(runs ...browser.ContextRun) []browser.ContextRun {
	out := make([]browser.ContextRun, 0, len(runs))
	for i := len(runs) - 1; i >= 0; i-- {
		out = append(out, runs[i])
	}

	return out
}

// A KEEP-ALIVE'S ANSWERED RUN IS COUNTED BY ITS CONTEXT'S ADDRESS AGAINST THE LAST MEASURED ANSWER
// BEFORE IT (#1565): one before the window still sets what the first in it is compared with; an
// unmeasured run is not comparable and leaves the last address as it was; an unknown answer is
// counted apart; a run no keep-alive started, and one not yet answered, are never counted; each
// context is its own; and the changed-address sign-outs are listed newest first.
func TestAReloginReportCountsEachRunAgainstItsContextsLastMeasuredAnswer(t *testing.T) {
	t.Parallel()

	until := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	since := until.Add(-7 * 24 * time.Hour)
	at := func(days float64) time.Time { return since.Add(time.Duration(days * float64(24*time.Hour))) }

	person := browser.ContextRun{SessionID: "person", CreatedAt: at(1), SignIn: browser.RunSignInNotProbed,
		Egress: browser.EgressMeasured, Address: "7.7.7.7"}
	pending := keepAliveRun("pending", at(1.5), browser.RunSignInPending, "6.6.6.6")

	a := contextRuns{ID: "ca", ExternalID: "user-a", Runs: newestFirst(
		keepAliveRun("a0", at(-2), browser.RunSignedIn, "1.1.1.1"), // before the window: sets the last address
		keepAliveRun("a1", at(1), browser.RunSignedIn, "1.1.1.1"),  // same
		person,
		pending,
		keepAliveRun("a2", at(2), browser.RunSignedOut, "2.2.2.2"), // changed, signed out
		keepAliveRun("a3", at(3), browser.RunSignedOut, ""),        // unmeasured: not comparable
		keepAliveRun("a4", at(4), browser.RunUnknown, "2.2.2.2"),   // same, unknown
		keepAliveRun("a5", at(5), browser.RunSignedIn, "3.3.3.3"),  // changed, signed in
		keepAliveRun("a6", at(8), browser.RunSignedOut, "9.9.9.9"), // after until: never counted
	)}

	b := contextRuns{ID: "cb", ExternalID: "user-b", Runs: newestFirst(
		keepAliveRun("b1", at(1), browser.RunSignedOut, "3.3.3.3"), // first measured: not comparable
		keepAliveRun("b2", at(6), browser.RunSignedOut, "4.4.4.4"), // changed, signed out
	)}

	got := reloginReportOf([]contextRuns{a, b}, since, until)

	want := []browser.ReloginCount{
		{Class: browser.ReloginSameAddress, Answered: 1, SignedOut: 0, Unknown: 1},
		{Class: browser.ReloginChangedAddress, Answered: 3, SignedOut: 2},
		{Class: browser.ReloginNotComparable, Answered: 2, SignedOut: 2},
	}

	if fmt.Sprint(got.Counts) != fmt.Sprint(want) {
		t.Errorf("the counts are %+v; want %+v", got.Counts, want)
	}

	if len(got.Relogins) != 2 || got.More ||
		got.Relogins[0] != (browser.Relogin{ContextID: "cb", ExternalID: "user-b", SessionID: "b2", At: at(6),
			From: "3.3.3.3", To: "4.4.4.4"}) ||
		got.Relogins[1] != (browser.Relogin{ContextID: "ca", ExternalID: "user-a", SessionID: "a2", At: at(2),
			From: "1.1.1.1", To: "2.2.2.2"}) {
		t.Errorf("the re-logins are %+v; want b2's then a2's, each from its context's last measured answer", got.Relogins)
	}

	if rate, ok := got.Counts[1].Rate(); !ok || rate != 2.0/3 {
		t.Errorf("the changed class's rate is %v, %t; want 2/3", rate, ok)
	}

	if _, ok := (browser.ReloginCount{Unknown: 3}).Rate(); ok {
		t.Error("a class with nothing answered signed in or out has a rate")
	}

	if !got.Since.Equal(since) || !got.Until.Equal(until) {
		t.Errorf("the window is %v to %v", got.Since, got.Until)
	}
}

// A REPORT LISTS AT MOST MaxRelogins CHANGED-ADDRESS SIGN-OUTS, THE NEWEST, AND SAYS MORE WERE LEFT
// OUT.
func TestAReloginReportListsTheNewestAndSaysMore(t *testing.T) {
	t.Parallel()

	until := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	since := until.Add(-7 * 24 * time.Hour)

	var runs []browser.ContextRun
	for i := range MaxRelogins + 2 {
		runs = append(runs, keepAliveRun(fmt.Sprintf("s%03d", i), since.Add(time.Duration(i)*time.Minute),
			browser.RunSignedOut, fmt.Sprintf("1.1.%d.%d", i/250, i%250)))
	}

	got := reloginReportOf([]contextRuns{{ID: "c", Runs: newestFirst(runs...)}}, since, until)

	if len(got.Relogins) != MaxRelogins || !got.More || got.Relogins[0].SessionID != fmt.Sprintf("s%03d", MaxRelogins+1) {
		t.Errorf("listed %d, more %t, newest %q; want the newest %d and more", len(got.Relogins), got.More,
			got.Relogins[0].SessionID, MaxRelogins)
	}
}

// AN APPLICATION'S REPORT IS READ FROM ITS LEDGER (#1565): each standing context's keep-alive runs
// with their answers and measured addresses, another application's never; and a window longer
// than an address is kept, or none, is refused.
func TestAnApplicationsReloginReportIsReadFromItsLedger(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixture(t)
	ctx := t.Context()
	now := f.clock.Now()
	other := newContext(t, f.a, f.app, "other")
	c := newContext(t, f.a, f.app, "user-1")

	write := func(context, session string, at time.Time, answer, addr string) {
		t.Helper()

		stamp := ts(at)

		if err := f.a.db.Tx(ctx, func(tx *sql.Tx) error {
			for _, stmt := range []struct {
				q    string
				args []any
			}{
				{`INSERT INTO browser_keepalive_runs (id, context_id, application_id, slot, session_id, answer,
					created_at) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
					[]any{"k" + session, context, f.app.ID, stamp, session, answer, stamp}},
				{`INSERT INTO browser_sessions (id, application_id, context_id, golden_id, state, asked,
					idle_timeout_s, deadline, start_by, last_activity_at, created_at, keep_alive_run) VALUES
					($1, $2, $3, 'g', 'released', '{}', 300, $4, $4, $4, $4, $5)`,
					[]any{session, f.app.ID, context, stamp, "k" + session}},
				{`INSERT INTO browser_session_egress (session_id, probe, address, created_at, measured_at)
					VALUES ($1, $2, $3, $4, $4)`, []any{session, "p" + session, addr, stamp}},
			} {
				if _, err := tx.ExecContext(ctx, stmt.q, stmt.args...); err != nil {
					return err
				}
			}

			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	day := 24 * time.Hour
	write(c.ID, "5e550000000000000000000000000001", now.Add(-10*day), "signed_in", "1.1.1.1")
	write(c.ID, "5e550000000000000000000000000002", now.Add(-2*day), "signed_out", "2.2.2.2")
	write(other.ID, "5e550000000000000000000000000003", now.Add(-1*day), "signed_in", "3.3.3.3")

	got, err := f.a.ReloginReport(ctx, f.app.ID, 7*day)
	if err != nil {
		t.Fatalf("ReloginReport: %v", err)
	}

	if got.Counts[1].Class != browser.ReloginChangedAddress || got.Counts[1].SignedOut != 1 ||
		got.Counts[2].Answered != 1 || got.Counts[0].Answered != 0 || len(got.Relogins) != 1 ||
		got.Relogins[0].From != "1.1.1.1" || got.Relogins[0].To != "2.2.2.2" || got.Relogins[0].ExternalID != "user-1" {
		t.Errorf("the report is %+v; want user-1's sign-out at a changed address, other's first answer not comparable",
			got)
	}

	if !got.Until.Equal(now) || !got.Since.Equal(now.Add(-7*day)) {
		t.Errorf("the window is %v to %v; want the 7 days before now", got.Since, got.Until)
	}

	// ANOTHER APPLICATION'S: none of these.
	another, err := f.a.CreateApplication(ctx, NewApplication{Name: "another",
		Owner:  ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"})
	if err != nil {
		t.Fatal(err)
	}

	if got, err := f.a.ReloginReport(ctx, another.ID, 7*day); err != nil || got.Counts[1].Answered != 0 ||
		got.Counts[2].Answered != 0 || len(got.Relogins) != 0 {
		t.Errorf("another application's report is %+v, %v; want nothing of these", got, err)
	}

	for _, window := range []time.Duration{0, MaxReloginWindow + time.Hour} {
		if _, err := f.a.ReloginReport(ctx, f.app.ID, window); !errors.Is(err, ErrReloginWindow) {
			t.Errorf("a window of %s answered %v; want ErrReloginWindow", window, err)
		}
	}
}
