package fleetops

import (
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/state"
)

// contextWithRuns writes application app's context "user-1" and two sessions started from it at
// stateDir, as the ledger holds them: an older one ended, its address measured, and a newer one
// running, probed with nothing recorded. It answers the context's id.
func contextWithRuns(t *testing.T, stateDir, app string) string {
	t.Helper()

	const (
		contextID = "c0ffee00c0ffee00c0ffee00c0ffee00"
		stamp     = "2006-01-02T15:04:05.000000000Z07:00"
	)

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	defer func() { _ = db.Close() }()

	t0 := time.Now().UTC().Add(-time.Hour)
	at := func(d time.Duration) string { return t0.Add(d).Format(stamp) }

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, stmt := range []struct {
			q    string
			args []any
		}{
			{`INSERT INTO browser_contexts (id, application_id, external_id, chosen, created_at) VALUES (?, ?, ?, ?, ?)`,
				[]any{contextID, app, "user-1", "{}", at(0)}},
			{`INSERT INTO browser_sessions (id, application_id, context_id, golden_id, state, asked, idle_timeout_s,
				deadline, start_by, last_activity_at, created_at, ended_at, release_reason) VALUES
				(?, ?, ?, 'g', 'released', '{}', 300, ?, ?, ?, ?, ?, 'explicit')`,
				[]any{"5e550001000000000000000000000001", app, contextID, at(time.Hour), at(time.Minute), at(0), at(0),
					at(time.Minute)}},
			{`INSERT INTO browser_sessions (id, application_id, context_id, golden_id, state, asked, idle_timeout_s,
				deadline, start_by, last_activity_at, created_at, egress_preference) VALUES (?, ?, ?, 'g', 'running', '{}',
				300, ?, ?, ?, ?, 'at_last_address')`,
				[]any{"5e550002000000000000000000000002", app, contextID, at(2 * time.Hour), at(31 * time.Minute),
					at(30 * time.Minute), at(30 * time.Minute)}},
			{`INSERT INTO browser_session_egress (session_id, probe, address, created_at, measured_at) VALUES
				(?, 'p1', '9.9.9.9', ?, ?)`, []any{"5e550001000000000000000000000001", at(0), at(0)}},
			{`INSERT INTO browser_session_egress (session_id, probe, created_at) VALUES (?, 'p2', ?)`,
				[]any{"5e550002000000000000000000000002", at(30 * time.Minute)}},
			// ITS READY VERSION, WRITTEN BY THE OLDER SESSION: its last address is that one's.
			{`INSERT INTO browser_context_versions (id, context_id, session_id, state, golden_id, object_key, store,
				data_key_id, save_by, created_at) VALUES ('7e500001000000000000000000000001', ?, ?, 'ready', 'g', 'o',
				's', 'd', ?, ?)`, []any{contextID, "5e550001000000000000000000000001", at(time.Hour), at(time.Minute)}},
			{`UPDATE browser_contexts SET ready_version = '7e500001000000000000000000000001' WHERE id = ?`,
				[]any{contextID}},
		} {
			if _, err := tx.ExecContext(t.Context(), stmt.q, stmt.args...); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("write the context's runs: %v", err)
	}

	return contextID
}

// AN OPERATOR READS A CONTEXT'S RUNS (#1565): by its external id or its id, newest first, each
// with what is known of its address and its sign-in said apart, as text or JSON, a limit saying
// that older runs are not shown; and an unknown context, another application's, or a command
// missing a name is refused in words.
func TestAnOperatorReadsAContextsRuns(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	apps(t, cfg, "", "create", "--name", "backend", "--owner", "acme")
	apps(t, cfg, "", "create", "--name", "other", "--owner", "acme")

	var appID string

	withLedger(t, cfg, func(a *alloc.Allocator) {
		ap, err := a.ApplicationNamed(t.Context(), "backend")
		if err != nil {
			t.Fatal(err)
		}

		appID = ap.ID
	})

	contextID := contextWithRuns(t, stateDir, appID)

	out, _ := apps(t, cfg, "", "contexts", "runs", "backend", "user-1")
	for _, want := range []string{`Context "user-1" (` + contextID + `) of application "backend": last address ` +
		"9.9.9.9, its saving session 5e550001000000000000000000000001's", "session 5e550002000000000000000000000002, " +
		"created", "running: address unknown (probed, nothing recorded) (placed on a host last measured at its last " +
		"address); sign-in not probed",
		"session 5e550001000000000000000000000001", "released: address 9.9.9.9"} {
		if !strings.Contains(out, want) {
			t.Errorf("contexts runs printed %q; want it to say %q", out, want)
		}
	}

	if strings.Index(out, "\nsession 5e550002") > strings.Index(out, "\nsession 5e550001") {
		t.Errorf("the runs are not newest first: %q", out)
	}

	// BY ITS ID, AS JSON: its last address beside its runs.
	shown, _ := apps(t, cfg, "", "contexts", "runs", "--json", "backend", contextID)

	var got contextRunsJSON
	if err := json.Unmarshal([]byte(shown), &got); err != nil || len(got.Runs) != 2 || got.More ||
		got.LastEgress == nil || got.LastEgress.Address != "9.9.9.9" || got.LastEgress.State != "measured" ||
		got.Runs[0].Egress != "unmeasured" || got.Runs[0].Address != "" || got.Runs[0].EndedAt != nil ||
		got.Runs[1].Egress != "measured" || got.Runs[1].Address != "9.9.9.9" || got.Runs[1].MeasuredAt == nil ||
		got.Runs[1].EndedAt == nil || got.Runs[1].SignIn != "not_probed" ||
		got.Runs[0].Session != "5e550002000000000000000000000002" || got.Runs[0].Preference != "at_last_address" ||
		got.Runs[1].Preference != "" {
		t.Errorf("contexts runs --json by its id printed %s (%v)", shown, err)
	}

	if out, _ := apps(t, cfg, "", "contexts", "runs", "backend", "user-1", "--limit", "1"); strings.Count(out,
		"\nsession ") != 1 || !strings.Contains(out, "Older runs are not shown") {
		t.Errorf("contexts runs --limit 1 printed %q", out)
	}

	for _, c := range []struct {
		args []string
		why  string
	}{
		{[]string{"contexts", "runs", "backend", "nobody"}, "no context of id or external id"},
		{[]string{"contexts", "runs", "other", "user-1"}, "no context of id or external id"},
		{[]string{"contexts", "runs", "backend"}, "usage"},
		{[]string{"contexts", "runs", "backend", "user-1", "extra"}, "unexpected argument"},
		{[]string{"contexts", "runs", "backend", "user-1", "--limit", "0"}, "at least 1"},
		{[]string{"contexts", "list"}, "try runs"},
	} {
		if err := appsErr(t, cfg, "", c.args...); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("%q answered %v; want a refusal saying %q", c.args, err, c.why)
		}
	}
}

// A COMMAND'S NAMES ARE ON EITHER SIDE OF ITS FLAGS, AND EVERY ARGUMENT AFTER A "--" IS ONE: a name
// that begins with a dash is given after it; more names than the command takes are refused.
func TestNamesAreReadOnEitherSideOfTheFlagsAndAfterADoubleDash(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		args  []string
		names []string
		limit int
		err   string
	}{
		{[]string{"app", "ctx"}, []string{"app", "ctx"}, 50, ""},
		{[]string{"--limit", "3", "app", "ctx"}, []string{"app", "ctx"}, 3, ""},
		{[]string{"app", "--limit", "4", "ctx"}, []string{"app", "ctx"}, 4, ""},
		{[]string{"app", "ctx", "--limit", "5"}, []string{"app", "ctx"}, 5, ""},
		{[]string{"--limit", "6", "--", "app", "-ctx"}, []string{"app", "-ctx"}, 6, ""},
		{[]string{"app", "--", "--limit"}, []string{"app", "--limit"}, 50, ""},
		{[]string{"app", "ctx", "--"}, []string{"app", "ctx"}, 50, ""},
		{[]string{"app", "ctx", "more"}, nil, 50, "unexpected argument \"more\""},
		{[]string{"app", "--", "ctx", "more"}, nil, 50, "unexpected argument \"more\""},
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		limit := fs.Int("limit", 50, "")

		names, err := parseNames(fs, c.args, 2)

		switch {
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%q answered %v, want %q", c.args, err, c.err)
		case c.err == "" && (err != nil || !slices.Equal(names, c.names) || *limit != c.limit):
			t.Errorf("%q read %q with --limit %d, %v; want %q and %d", c.args, names, *limit, err, c.names, c.limit)
		}
	}
}

// EVERY PREFERENCE IS SAID IN ITS OWN WORDS (#1565), and none to prefer says nothing.
func TestEveryPreferenceIsSaidInItsOwnWords(t *testing.T) {
	t.Parallel()

	seen := map[string]bool{}

	for p, want := range map[browser.EgressPreference]string{
		browser.PreferenceAtLastAddress:          "last measured at its last address",
		browser.PreferenceLastAddressUnavailable: "no host at its last address could take it",
		browser.PreferenceNoHostAtLastAddress:    "no host was last measured at its last address",
		browser.PreferenceNotRecorded:            "placed before billet recorded",
		browser.PreferenceUnreadable:             "not one billet wrote",
	} {
		got := preferenceWords(p)
		if !strings.Contains(got, want) || seen[got] {
			t.Errorf("%q is said %q; want it to say %q, in words of its own", p, got, want)
		}

		seen[got] = true
	}

	if got := preferenceWords(browser.PreferenceNone); got != "" {
		t.Errorf("none to prefer is said %q, want nothing", got)
	}
}

// AN OPERATOR READS AN APPLICATION'S STRICT CONTEXTS BY THEIR PIN (#1565), as text or JSON, one not yet
// pinned said so, a context that is not strict left out; and a context's runs say it is strict.
func TestAnOperatorReadsAnApplicationsStrictContexts(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	apps(t, cfg, "", "create", "--name", "backend", "--owner", "acme")

	var appID string

	withLedger(t, cfg, func(a *alloc.Allocator) {
		ap, err := a.ApplicationNamed(t.Context(), "backend")
		if err != nil {
			t.Fatal(err)
		}

		appID = ap.ID
	})

	if out, _ := apps(t, cfg, "", "contexts", "strict", "backend"); !strings.Contains(out, "has no strict context") {
		t.Errorf("an application with no strict context printed %q", out)
	}

	contextID := contextWithRuns(t, stateDir, appID)

	withLedger(t, cfg, func(a *alloc.Allocator) {
		for _, c := range []alloc.BrowserContextRequest{
			{ApplicationID: appID, ExternalID: "waiting", Chosen: "{}", Strict: true},
			{ApplicationID: appID, ExternalID: "loose", Chosen: "{}"},
		} {
			if _, err := a.CreateBrowserContext(t.Context(), c); err != nil {
				t.Fatal(err)
			}
		}

		if _, err := a.SetContextStrict(t.Context(), appID, contextID, true, "application"); err != nil {
			t.Fatal(err)
		}
	})

	out, _ := apps(t, cfg, "", "contexts", "strict", "backend")
	for _, want := range []string{`context "user-1" (` + contextID + `): pinned to 9.9.9.9 since `,
		`context "waiting" (`, "not pinned yet: its next measured session pins it"} {
		if !strings.Contains(out, want) {
			t.Errorf("contexts strict printed %q; want it to say %q", out, want)
		}
	}

	if strings.Contains(out, "loose") {
		t.Errorf("contexts strict printed a context that is not strict: %q", out)
	}

	shown, _ := apps(t, cfg, "", "contexts", "strict", "--json", "backend")

	var got []strictContextJSON
	if err := json.Unmarshal([]byte(shown), &got); err != nil || len(got) != 2 {
		t.Fatalf("contexts strict --json printed %s (%v)", shown, err)
	}

	byExternal := map[string]strictContextJSON{got[0].ExternalID: got[0], got[1].ExternalID: got[1]}
	if p := byExternal["user-1"]; p.ID != contextID || p.Pin != "9.9.9.9" || p.PinnedAt == nil {
		t.Errorf("the pinned context printed %+v", p)
	}

	if w := byExternal["waiting"]; w.Pin != "" || w.PinnedAt != nil {
		t.Errorf("the context not yet pinned printed %+v", w)
	}

	if runs, _ := apps(t, cfg, "", "contexts", "runs", "backend", "user-1"); !strings.Contains(runs,
		"It is strict, pinned to 9.9.9.9") {
		t.Errorf("a strict context's runs printed %q", runs)
	}
}

// keepAliveRunsOf writes application app's context "user-2" and two keep-alive runs of it at
// stateDir, answered and measured as the ledger holds them: one signed in at 1.1.1.1 ten days ago,
// one signed out at 2.2.2.2 two days ago.
func keepAliveRunsOf(t *testing.T, stateDir, app string) string {
	t.Helper()

	const (
		contextID = "c0ffee00c0ffee00c0ffee00c0ffee02"
		stamp     = "2006-01-02T15:04:05.000000000Z07:00"
	)

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	defer func() { _ = db.Close() }()

	now := time.Now().UTC()

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO browser_contexts (id, application_id, external_id, chosen,
			created_at) VALUES (?, ?, ?, ?, ?)`, contextID, app, "user-2", "{}", now.Add(-20*24*time.Hour).Format(stamp)); err != nil {
			return err
		}

		for i, run := range []struct {
			ago          time.Duration
			answer, addr string
		}{{10 * 24 * time.Hour, "signed_in", "1.1.1.1"}, {2 * 24 * time.Hour, "signed_out", "2.2.2.2"}} {
			session := fmt.Sprintf("5e55000300000000000000000000000%d", i)
			at := now.Add(-run.ago).Format(stamp)

			for _, stmt := range []struct {
				q    string
				args []any
			}{
				{`INSERT INTO browser_keepalive_runs (id, context_id, application_id, slot, session_id, answer,
					created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`, []any{"k" + session, contextID, app, at, session, run.answer, at}},
				{`INSERT INTO browser_sessions (id, application_id, context_id, golden_id, state, asked, idle_timeout_s,
					deadline, start_by, last_activity_at, created_at, keep_alive_run) VALUES
					(?, ?, ?, 'g', 'released', '{}', 300, ?, ?, ?, ?, ?)`, []any{session, app, contextID, at, at, at, at,
					"k" + session}},
				{`INSERT INTO browser_session_egress (session_id, probe, address, created_at, measured_at) VALUES
					(?, ?, ?, ?, ?)`, []any{session, "p" + session, run.addr, at, at}},
			} {
				if _, err := tx.ExecContext(t.Context(), stmt.q, stmt.args...); err != nil {
					return err
				}
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("write the keep-alive runs: %v", err)
	}

	return contextID
}

// AN OPERATOR READS AN APPLICATION'S RE-LOGIN REPORT (#1565): each class's runs and rate, saying it
// is a correlation, the changed-address sign-out with both addresses, as text or JSON; and a window
// outside 1 to 30 days is refused in words.
func TestAnOperatorReadsAnApplicationsReloginReport(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	apps(t, cfg, "", "create", "--name", "backend", "--owner", "acme")

	var appID string

	withLedger(t, cfg, func(a *alloc.Allocator) {
		ap, err := a.ApplicationNamed(t.Context(), "backend")
		if err != nil {
			t.Fatal(err)
		}

		appID = ap.ID
	})

	contextID := keepAliveRunsOf(t, stateDir, appID)

	out, _ := apps(t, cfg, "", "contexts", "relogins", "backend")
	for _, want := range []string{"a correlation, never a cause",
		"at another address than its context's last measured answer: 1 answered, 1 signed out, 100.0% signed out",
		"at the same address as its context's last measured answer: 0 answered, 0 signed out, no answer to rate",
		`context "user-2" (` + contextID + `), session 5e550003000000000000000000000001`, "1.1.1.1, then 2.2.2.2"} {
		if !strings.Contains(out, want) {
			t.Errorf("contexts relogins printed %q; want it to say %q", out, want)
		}
	}

	// ONE DAY: the signed-out run two days ago is outside it.
	if out, _ := apps(t, cfg, "", "contexts", "relogins", "--days", "1", "backend"); !strings.Contains(out,
		"No run was signed out at another address") {
		t.Errorf("a one-day report printed %q", out)
	}

	shown, _ := apps(t, cfg, "", "contexts", "relogins", "--json", "backend")

	var got reloginsJSON
	if err := json.Unmarshal([]byte(shown), &got); err != nil || len(got.Classes) != 3 ||
		got.Classes[1].Class != "changed_address" || got.Classes[1].Rate == nil || *got.Classes[1].Rate != 1 ||
		got.Classes[0].Rate != nil || len(got.Relogins) != 1 || got.Relogins[0].FromAddress != "1.1.1.1" ||
		got.Relogins[0].ToAddress != "2.2.2.2" {
		t.Errorf("contexts relogins --json printed %s (%v)", shown, err)
	}

	for _, days := range []string{"0", "31"} {
		if err := appsErr(t, cfg, "", "contexts", "relogins", "--days", days, "backend"); err == nil ||
			!strings.Contains(err.Error(), "--days is 1 to 30") {
			t.Errorf("--days %s answered %v", days, err)
		}
	}
}
