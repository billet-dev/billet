package fleetops

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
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
				deadline, start_by, last_activity_at, created_at) VALUES (?, ?, ?, 'g', 'running', '{}', 300, ?, ?, ?, ?)`,
				[]any{"5e550002000000000000000000000002", app, contextID, at(2 * time.Hour), at(31 * time.Minute),
					at(30 * time.Minute), at(30 * time.Minute)}},
			{`INSERT INTO browser_session_egress (session_id, probe, address, created_at, measured_at) VALUES
				(?, 'p1', '9.9.9.9', ?, ?)`, []any{"5e550001000000000000000000000001", at(0), at(0)}},
			{`INSERT INTO browser_session_egress (session_id, probe, created_at) VALUES (?, 'p2', ?)`,
				[]any{"5e550002000000000000000000000002", at(30 * time.Minute)}},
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
	for _, want := range []string{`Context "user-1" (` + contextID + `) of application "backend": last address none`,
		"session 5e550002000000000000000000000002, a key's", "running: address unknown (probed, nothing recorded); " +
			"sign-in not probed", "session 5e550001000000000000000000000001", "released: address 9.9.9.9"} {
		if !strings.Contains(out, want) {
			t.Errorf("contexts runs printed %q; want it to say %q", out, want)
		}
	}

	if strings.Index(out, "5e550002") > strings.Index(out, "5e550001") {
		t.Errorf("the runs are not newest first: %q", out)
	}

	shown, _ := apps(t, cfg, "", "contexts", "runs", "--json", "backend", contextID)

	var got []contextRunJSON
	if err := json.Unmarshal([]byte(shown), &got); err != nil || len(got) != 2 ||
		got[0].Egress != "unmeasured" || got[0].Address != "" || got[0].EndedAt != nil ||
		got[1].Egress != "measured" || got[1].Address != "9.9.9.9" || got[1].MeasuredAt == nil ||
		got[1].EndedAt == nil || got[1].SignIn != "not_probed" {
		t.Errorf("contexts runs --json by its id printed %s (%v)", shown, err)
	}

	if out, _ := apps(t, cfg, "", "contexts", "runs", "backend", "user-1", "--limit", "1"); strings.Count(out,
		"session ") != 1 || !strings.Contains(out, "Older runs are not shown") {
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
