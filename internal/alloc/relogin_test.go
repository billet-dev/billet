package alloc

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/browser"
)

// answered is a keep-alive's run of context, created at, answered answer, measured at addr ("" for
// none).
func answered(context, id string, at time.Time, answer browser.RunSignIn, addr string) reloginRun {
	return reloginRun{ContextID: context, ExternalID: "ext-" + context, SessionID: id, At: at, SignIn: answer,
		Address: addr}
}

// classified is runs, given oldest first, counted over [since, until).
func classified(since, until time.Time, runs ...reloginRun) browser.ReloginReport {
	c := newReloginClassifier(since, until)
	for _, r := range runs {
		c.add(r)
	}

	return c.report()
}

// A KEEP-ALIVE'S ANSWERED RUN IS COUNTED AGAINST ITS CONTEXT'S PREVIOUS ANSWERED RUN, COMPARABLE ONLY
// WHERE BOTH WERE MEASURED (#1565): one before the window still sets what the first in it is compared
// with; an unknown answer is counted apart, yet moves what the next is compared with; an unmeasured
// run is not comparable and leaves the next one not comparable too, never compared with an address
// from before it; a run not answered (pending, unreadable) is neither counted nor compared; each
// context is its own; and the changed-address sign-outs are listed newest first with both addresses.
func TestAReloginReportCountsEachRunAgainstItsContextsPreviousAnswer(t *testing.T) {
	t.Parallel()

	until := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	since := until.Add(-7 * 24 * time.Hour)
	at := func(days float64) time.Time { return since.Add(time.Duration(days * float64(24*time.Hour))) }

	got := classified(since, until,
		answered("a", "a0", at(-2), browser.RunSignedIn, "1.1.1.1"),          // before the window
		answered("b", "b1", at(0.5), browser.RunSignedOut, "3.3.3.3"),        // b's first: not comparable
		answered("a", "a1", at(1), browser.RunSignedIn, "1.1.1.1"),           // same
		answered("a", "a2", at(2), browser.RunSignedOut, "2.2.2.2"),          // changed, signed out
		answered("a", "a3", at(3), browser.RunSignedOut, ""),                 // unmeasured: not comparable
		answered("a", "a4", at(3.5), browser.RunUnknown, "5.5.5.5"),          // after an unmeasured: not comparable
		answered("a", "pending", at(4), browser.RunSignInPending, "6.6.6.6"), // not answered: neither
		answered("a", "garbled", at(4.5), browser.RunSignInUnreadable, "7.7.7.7"),
		answered("a", "a5", at(5), browser.RunSignedOut, "3.3.3.3"), // changed from a4's, the unknown's
		answered("b", "b2", at(6), browser.RunSignedOut, "4.4.4.4"), // changed, signed out
		answered("a", "a6", at(8), browser.RunSignedOut, "9.9.9.9"), // after until: never counted
	)

	want := []browser.ReloginCount{
		{Class: browser.ReloginSameAddress, Answered: 1},
		{Class: browser.ReloginChangedAddress, Answered: 3, SignedOut: 3},
		{Class: browser.ReloginNotComparable, Answered: 2, SignedOut: 2, Unknown: 1},
	}

	if fmt.Sprint(got.Counts) != fmt.Sprint(want) {
		t.Errorf("the counts are %+v; want %+v", got.Counts, want)
	}

	wantRelogins := []browser.Relogin{
		{ContextID: "b", ExternalID: "ext-b", SessionID: "b2", At: at(6), From: "3.3.3.3", To: "4.4.4.4"},
		{ContextID: "a", ExternalID: "ext-a", SessionID: "a5", At: at(5), From: "5.5.5.5", To: "3.3.3.3"},
		{ContextID: "a", ExternalID: "ext-a", SessionID: "a2", At: at(2), From: "1.1.1.1", To: "2.2.2.2"},
	}

	if fmt.Sprint(got.Relogins) != fmt.Sprint(wantRelogins) || got.More {
		t.Errorf("the re-logins are %+v (more %t); want %+v", got.Relogins, got.More, wantRelogins)
	}

	if rate, ok := got.Counts[0].Rate(); !ok || rate != 0 {
		t.Errorf("the same-address rate is %v, %t; want 0", rate, ok)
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

	var runs []reloginRun
	for i := range MaxRelogins + 2 {
		runs = append(runs, answered("c", fmt.Sprintf("s%03d", i), since.Add(time.Duration(i)*time.Minute),
			browser.RunSignedOut, fmt.Sprintf("1.1.%d.%d", i/250, i%250)))
	}

	got := classified(since, until, runs...)

	if len(got.Relogins) != MaxRelogins || !got.More || got.Relogins[0].SessionID != fmt.Sprintf("s%03d", MaxRelogins+1) ||
		got.Relogins[MaxRelogins-1].SessionID != "s002" {
		t.Errorf("listed %d, more %t, newest %q, oldest %q; want the newest %d and more", len(got.Relogins), got.More,
			got.Relogins[0].SessionID, got.Relogins[len(got.Relogins)-1].SessionID, MaxRelogins)
	}
}

// AN APPLICATION'S REPORT IS READ FROM ITS LEDGER (#1565): its standing contexts' keep-alive runs, a
// page at a time past the first page, from no earlier than the time an address is kept before now,
// with their answers and measured addresses; never another application's keep-alive, nor a run whose
// session is another application's; and a window longer than an address is kept, or none, refused.
func TestAnApplicationsReloginReportIsReadFromItsLedger(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixture(t)
	ctx := t.Context()
	now := f.clock.Now()
	day := 24 * time.Hour

	busy := newContext(t, f.a, f.app, "busy")
	old := newContext(t, f.a, f.app, "old")
	c := newContext(t, f.a, f.app, "user-1")
	gap := newContext(t, f.a, f.app, "gap")
	gone := newContext(t, f.a, f.app, "gone")

	another, err := f.a.CreateApplication(ctx, NewApplication{Name: "another",
		Owner:  ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"})
	if err != nil {
		t.Fatal(err)
	}

	theirs := newContext(t, f.a, another, "theirs")

	n := 0

	write := func(tx *sql.Tx, app, sessionApp, context string, at time.Time, answer, addr string) error {
		n++
		session := fmt.Sprintf("5e55%028d", n)
		stamp := ts(at)

		for _, stmt := range []struct {
			q    string
			args []any
		}{
			{`INSERT INTO browser_keepalive_runs (id, context_id, application_id, slot, session_id, answer, created_at,
				ended_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $7)`,
				[]any{fmt.Sprintf("4e55%028d", n), context, app, stamp, session, answer, stamp}},
			{`INSERT INTO browser_sessions (id, application_id, context_id, golden_id, state, asked, idle_timeout_s,
				deadline, start_by, last_activity_at, created_at, ended_at, keep_alive_run, release_reason) VALUES
				($1, $2, $3, 'g', 'released', '{}', 300, $4, $4, $4, $4, $4, $5, 'keep_alive')`,
				[]any{session, sessionApp, context, stamp, fmt.Sprintf("4e55%028d", n)}},
			{`INSERT INTO browser_session_egress (session_id, probe, address, created_at, measured_at)
				VALUES ($1, $2, $3, $4, $4)`, []any{session, "p" + session, addr, stamp}},
		} {
			// "-" IS A RUN NO PROBE WAS MADE FOR: no egress row at all.
			if addr == "-" && strings.Contains(stmt.q, "browser_session_egress") {
				continue
			}

			if _, err := tx.ExecContext(ctx, stmt.q, stmt.args...); err != nil {
				return err
			}
		}

		return nil
	}

	if err := f.a.db.Tx(ctx, func(tx *sql.Tx) error {
		// PAST THE FIRST PAGE: the busy context's runs at one address, signed in, then one signed out
		// at another.
		for i := range reloginPage + 1 {
			if err := write(tx, f.app.ID, f.app.ID, busy.ID, now.Add(-6*day+time.Duration(i)*time.Second),
				"signed_in", "8.8.8.8"); err != nil {
				return err
			}
		}

		for _, w := range []struct {
			app, sessionApp, context string
			ago                      time.Duration
			answer, addr             string
		}{
			{f.app.ID, f.app.ID, busy.ID, 5 * day, "signed_out", "8.8.4.4"},
			// OLDER THAN AN ADDRESS IS KEPT BEFORE NOW: never what the next is compared with.
			{f.app.ID, f.app.ID, old.ID, 31 * day, "signed_in", "1.1.1.1"},
			{f.app.ID, f.app.ID, old.ID, 3 * day, "signed_out", "2.2.2.2"},
			{f.app.ID, f.app.ID, c.ID, 10 * day, "signed_in", "1.1.1.1"},
			{f.app.ID, f.app.ID, c.ID, 2 * day, "signed_out", "2.2.2.2"},
			// AN ADDRESS UNKNOWN IN BETWEEN, through the ledger: no egress row, then one with no
			// address, each leaving the next not comparable rather than compared with 1.1.1.1.
			{f.app.ID, f.app.ID, gap.ID, 6 * day, "signed_in", "1.1.1.1"},
			{f.app.ID, f.app.ID, gap.ID, 5 * day, "signed_in", "-"},
			{f.app.ID, f.app.ID, gap.ID, 4 * day, "signed_out", "2.2.2.2"},
			{f.app.ID, f.app.ID, gap.ID, 3 * day, "signed_in", ""},
			{f.app.ID, f.app.ID, gap.ID, 1 * day, "signed_out", "3.3.3.3"},
			// A DELETED CONTEXT'S: never read.
			{f.app.ID, f.app.ID, gone.ID, 6 * day, "signed_in", "1.1.1.1"},
			{f.app.ID, f.app.ID, gone.ID, 2 * day, "signed_out", "2.2.2.2"},
			// ANOTHER APPLICATION'S SESSION ON THIS CONTEXT'S KEEP-ALIVE, and another's keep-alive.
			{f.app.ID, another.ID, c.ID, 1 * day, "signed_out", "3.3.3.3"},
			{another.ID, another.ID, theirs.ID, 1 * day, "signed_out", "4.4.4.4"},
		} {
			if err := write(tx, w.app, w.sessionApp, w.context, now.Add(-w.ago), w.answer, w.addr); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := f.a.DeleteBrowserContext(ctx, gone.ID, "application"); err != nil {
		t.Fatalf("DeleteBrowserContext: %v", err)
	}

	got, err := f.a.ReloginReport(ctx, f.app.ID, 7*day)
	if err != nil {
		t.Fatalf("ReloginReport: %v", err)
	}

	// THE GAP CONTEXT'S FIVE: its first not comparable, the next four too, each after one whose
	// address is unknown or being unknown itself.
	want := []browser.ReloginCount{
		{Class: browser.ReloginSameAddress, Answered: reloginPage},
		{Class: browser.ReloginChangedAddress, Answered: 2, SignedOut: 2},
		{Class: browser.ReloginNotComparable, Answered: 7, SignedOut: 3},
	}

	if fmt.Sprint(got.Counts) != fmt.Sprint(want) {
		t.Errorf("the counts are %+v; want %+v", got.Counts, want)
	}

	if len(got.Relogins) != 2 || got.Relogins[0].ExternalID != "user-1" || got.Relogins[0].From != "1.1.1.1" ||
		got.Relogins[0].To != "2.2.2.2" || got.Relogins[1].ExternalID != "busy" || got.Relogins[1].From != "8.8.8.8" {
		t.Errorf("the re-logins are %+v; want user-1's, then busy's", got.Relogins)
	}

	if !got.Until.Equal(now) || !got.Since.Equal(now.Add(-7*day)) {
		t.Errorf("the window is %v to %v; want the 7 days before now", got.Since, got.Until)
	}

	for _, window := range []time.Duration{0, MaxReloginWindow + time.Hour} {
		if _, err := f.a.ReloginReport(ctx, f.app.ID, window); !errors.Is(err, ErrReloginWindow) {
			t.Errorf("a window of %s answered %v; want ErrReloginWindow", window, err)
		}
	}

	if _, err := f.a.ReloginReport(ctx, "00000000000000000000000000000000", 7*day); !errors.Is(err,
		ErrApplicationNotFound) {
		t.Errorf("no application's report answered %v; want ErrApplicationNotFound", err)
	}
}

// A REPORT READS AT MOST ITS BOUND, AND EXACTLY ITS BOUND IS ANSWERED (#1565): one run more is
// could-not-tell, never a report read short; and runs created at the same instant are each read
// once across a page's edge, ordered by their id.
func TestAReloginReportReadsToItsBoundAndAcrossTies(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixture(t)
	ctx := t.Context()
	now := f.clock.Now()
	c := newContext(t, f.a, f.app, "tied")

	runs := 0

	add := func(at time.Time, addr string) {
		t.Helper()

		runs++
		session, run := fmt.Sprintf("5e55%028d", runs), fmt.Sprintf("4e55%028d", runs)
		stamp := ts(at)

		if err := f.a.db.Tx(ctx, func(tx *sql.Tx) error {
			for _, stmt := range []struct {
				q    string
				args []any
			}{
				{`INSERT INTO browser_keepalive_runs (id, context_id, application_id, slot, session_id, answer, created_at)
					VALUES ($1, $2, $3, $4, $5, 'signed_in', $6)`, []any{run, c.ID, f.app.ID, session, session, stamp}},
				{`INSERT INTO browser_sessions (id, application_id, context_id, golden_id, state, asked, idle_timeout_s,
					deadline, start_by, last_activity_at, created_at, keep_alive_run) VALUES ($1, $2, $3, 'g', 'released',
					'{}', 300, $4, $4, $4, $4, $5)`, []any{session, f.app.ID, c.ID, stamp, run}},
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

	// FIVE AT ONE INSTANT, read two at a time: each once, in their ids' order, so the four after the
	// first are at the same address as the one before.
	tied := now.Add(-24 * time.Hour)
	for range 5 {
		add(tied, "1.1.1.1")
	}

	got, err := f.a.reloginReport(ctx, f.app.ID, 7*24*time.Hour, 2, 10)
	if err != nil {
		t.Fatalf("reloginReport: %v", err)
	}

	if got.Counts[0].Answered != 4 || got.Counts[2].Answered != 1 {
		t.Errorf("five tied runs read two at a time were counted %+v; want four at the same address, one not "+
			"comparable", got.Counts)
	}

	// EXACTLY THE BOUND IS ANSWERED, a bound a whole number of pages, whose last page is full; ONE
	// MORE IS COULD-NOT-TELL.
	add(now.Add(-2*time.Hour), "1.1.1.1")

	if _, err := f.a.reloginReport(ctx, f.app.ID, 7*24*time.Hour, 2, 6); err != nil {
		t.Errorf("exactly the bound's runs, three full pages, answered %v", err)
	}

	add(now.Add(-time.Hour), "1.1.1.1")

	if _, err := f.a.reloginReport(ctx, f.app.ID, 7*24*time.Hour, 2, 6); !errors.Is(err, ErrReloginTooManyRuns) {
		t.Errorf("one run past the bound answered %v; want ErrReloginTooManyRuns", err)
	}
}
