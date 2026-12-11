package fleetops

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/state"
)

// auditedRows writes records of the audit an hour back, as the ledger would have them: the
// export reads no range that is not yet whole, so records made now are not in any.
func auditedRows(t *testing.T, stateDir string, rows [][]string) {
	t.Helper()

	seedLedger(t, stateDir)

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	defer func() { _ = db.Close() }()

	at := time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15:04:05.000000000Z07:00")

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, r := range rows {
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO application_events (id, at, kind, application_id,
				key_id, actor, detail, subject, source, key_prefix, uses) VALUES ($1, $2, $3, $4, '', $5, $6, $7, $8, '',
				1)`, r[0], at, r[1], r[2], r[3], r[4], r[5], r[6]); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// AN OPERATOR EXPORTS AN APPLICATION'S AUDIT OVER A RANGE OF TIME, one JSON object a line,
// with whom each record names as acting and billet's words for it, of the application
// named alone; or every application's with none named. A range not yet whole is refused.
func TestAnOperatorExportsAnApplicationsAudit(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	apps(t, cfg, "", "create", "--name", "backend", "--owner", "acme")
	apps(t, cfg, "", "create", "--name", "other", "--owner", "acme")

	a, closeDB, err := ControlPlaneAllocator(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	closed := false
	t.Cleanup(func() {
		if !closed {
			closeDB()
		}
	})

	ids := map[string]string{}

	for _, name := range []string{"backend", "other"} {
		ap, err := a.ApplicationNamed(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}

		ids[name] = ap.ID
	}

	closeDB()

	closed = true

	backend, other := ids["backend"], ids["other"]

	auditedRows(t, stateDir, [][]string{
		{strings.Repeat("a", 32), "session_started", backend, application.ActorKey(backend, strings.Repeat("k", 32)),
			"", "session:s1", "203.0.113.7"},
		{strings.Repeat("b", 32), "context_deleted", backend, application.ActorOperator("alice"), "billet's words",
			"context:c1", ""},
		{strings.Repeat("c", 32), "session_started", other, "controller", "", "session:s2", ""},
	})

	out, _ := apps(t, cfg, "", "audit", "backend", "--since", "2h")

	var got []auditJSON

	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var r auditJSON
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("not a JSON line: %q: %v", line, err)
		}

		got = append(got, r)
	}

	if len(got) != 2 || got[0].ID != strings.Repeat("a", 32) || got[0].Source != "203.0.113.7" ||
		got[1].Actor != "operator alice" || got[1].Detail != "billet's words" || got[1].ApplicationID != backend {
		t.Fatalf("the export of backend printed %s", out)
	}

	if all, _ := apps(t, cfg, "", "audit", "--since", "2h"); strings.Count(all, "\n") != 3 ||
		!strings.Contains(all, other) {
		t.Fatalf("the export of every application printed %s", all)
	}

	for args, want := range map[string]string{
		"audit backend":                       "usage: billet applications audit",
		"audit backend --since 2h --until 1m": "--until is at most 2m0s ago",
		"audit backend --since 1h --until 2h": "--since is before --until",
		"audit backend --since yesterday":     "--since: an RFC 3339 time, or a span",
		"audit backend --since 2h --limit -1": "--limit is at least 1",
	} {
		if err := appsErr(t, cfg, "", strings.Fields(args)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s answered %v; want one saying %q", args, err, want)
		}
	}
}

// AN EXPORT PAST A PAGE PRINTS EVERY RECORD ONCE, IN ORDER, though every one shares its
// time; and one cut short by --limit prints that many and fails, saying the range holds
// more, never reading as the whole range.
func TestAnExportPastAPageIsWholeOrSaysItIsNot(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	apps(t, cfg, "", "create", "--name", "backend", "--owner", "acme")

	a, closeDB, err := ControlPlaneAllocator(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	ap, err := a.ApplicationNamed(t.Context(), "backend")

	closeDB()

	if err != nil {
		t.Fatal(err)
	}

	rows := make([][]string, 0, auditExportPage*2+1)
	for i := range auditExportPage*2 + 1 {
		rows = append(rows, []string{fmt.Sprintf("%032x", i+1), "session_started", ap.ID, "controller", "",
			"session:s", ""})
	}

	auditedRows(t, stateDir, rows)

	out, _ := apps(t, cfg, "", "audit", "backend", "--since", "2h")

	lines := strings.Split(strings.TrimSpace(out), "\n")

	var sessions []string

	for _, line := range lines {
		var r auditJSON
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("not a JSON line: %q: %v", line, err)
		}

		if r.Kind == "session_started" {
			sessions = append(sessions, r.ID)
		}
	}

	// EACH ONCE AND IN ORDER: their ids strictly increasing, all of them.
	ordered := slices.IsSortedFunc(sessions, func(x, y string) int {
		if x <= y { // an id equal to the last is out of order: each once
			return -1
		}

		return 1
	})

	if len(sessions) != len(rows) || !ordered {
		t.Fatalf("the export printed %d of %d records, each once in order %v", len(sessions), len(rows), ordered)
	}

	if err := appsErr(t, cfg, "", "audit", "backend", "--since", "2h", "--limit", "3"); err == nil ||
		!strings.Contains(err.Error(), "printed 3 records, the --limit; the range holds more") {
		t.Fatalf("an export cut short by --limit answered %v", err)
	}

	if err := appsErr(t, cfg, "", "audit", "backend", "--since", "2h", "--limit",
		strconv.Itoa(len(lines))); err != nil {
		t.Fatalf("an export of exactly its --limit answered %v", err)
	}
}
