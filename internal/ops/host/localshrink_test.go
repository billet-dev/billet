package host

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/state"
)

// ledgerRows is what the ledger's file holds: every row of every table, its size, and how
// many of its pages are free.
type ledgerRows struct {
	rows map[string][]string
	size int64
	free int
}

func readLedgerRows(t *testing.T, stateDir string) ledgerRows {
	t.Helper()

	path := filepath.Join(stateDir, "billet.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)

	out := ledgerRows{rows: map[string][]string{}}
	// THE LOG IS FOLDED IN FIRST, so the size is the ledger's and not what its log holds.
	if _, err := db.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatalf("fold the log in: %v", err)
	}
	if err := db.QueryRowContext(t.Context(), `PRAGMA freelist_count`).Scan(&out.free); err != nil {
		t.Fatalf("free pages: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	out.size = info.Size()

	// THE SCHEMA IS COMPARED WITH THE ROWS, so an index lost on the way is seen.
	out.rows["sqlite_master"] = textRows(t, db, `SELECT type, name, tbl_name, sql FROM sqlite_master`)
	for _, table := range textRows(t, db, `SELECT name FROM sqlite_master WHERE type = 'table'`) {
		out.rows[table] = textRows(t, db, `SELECT * FROM "`+table+`"`)
	}

	return out
}

// textRows is a query's rows, each as text, sorted.
func textRows(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()

	rows, err := db.QueryContext(t.Context(), query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	var out []string
	for rows.Next() {
		cells, into := make([]any, len(columns)), make([]any, len(columns))
		for i := range cells {
			into[i] = &cells[i]
		}
		if err := rows.Scan(into...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		if len(cells) == 1 {
			out = append(out, fmt.Sprint(cells[0]))
			continue
		}
		out = append(out, fmt.Sprintf("%#v", cells))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	slices.Sort(out)

	return out
}

// A BACKUP TAKEN WITH NOTHING RUNNING AND RECOVERED OVER ITS OWN LEDGER GIVES BACK THE
// ROOM A RETENTION FREED, AND CHANGES NOTHING ELSE: every row of every table, and the schema, is the one
// that was there, but for the seal a recovery leaves. The scheduler's ids are why it is
// held row by row: one lost would be given to a second job.
func TestARecoveryFromAFreshBackupShrinksTheLedgerAndKeepsEveryRow(t *testing.T) {
	stubLifecycleLock(t)

	f := newBackupFixture(t, true)
	releaseEverything(t, f, populateLedger(t, f))

	db, err := state.OpenAdmin(t.Context(), f.stateDir)
	if err != nil {
		t.Fatalf("OpenAdmin: %v", err)
	}
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, stmt := range []string{
			`WITH RECURSIVE s(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM s WHERE n < 20000)
				INSERT INTO job_identities (job_id, internal_id) SELECT 'job-' || n || hex(randomblob(100)), -n FROM s`,
			// WHAT A RETENTION LEAVES: the lowest id, the newest jobs', and what it deleted.
			`DELETE FROM job_identities WHERE internal_id > -19900`,
			`INSERT INTO job_history_trims (id, jobs, first_at, last_at, finished_through, usage_through)
				VALUES (1, 19899, '2026-12-01T00:00:00Z', '2026-12-02T00:00:00Z', '2026-09-01T00:00:00Z', 19899)`,
		} {
			if _, err := tx.ExecContext(t.Context(), stmt); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("fill and empty the ledger: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	before := readLedgerRows(t, f.stateDir)
	if before.free < 500 || len(before.rows["job_identities"]) != 101 {
		t.Fatalf("%d free pages and %d ids; the retention's shape was not staged", before.free,
			len(before.rows["job_identities"]))
	}

	if err := cmdLocalRecover(t.Context(), processEnv(), []string{
		"--config", f.configPath, "--from", backupInto(t, f), "--old-controller-fenced",
	}); err != nil {
		t.Fatalf("billet local recover: %v", err)
	}

	after := readLedgerRows(t, f.stateDir)
	if after.size > before.size/2 || after.free > 5 {
		t.Errorf("the ledger is %d bytes with %d free pages, from %d with %d; want it smaller", after.size, after.free,
			before.size, before.free)
	}
	if len(after.rows) != len(before.rows) {
		t.Errorf("%d tables, want %d", len(after.rows), len(before.rows))
	}
	var changed []string
	for table, rows := range before.rows {
		if !slices.Equal(rows, after.rows[table]) {
			changed = append(changed, table)
		}
	}
	slices.Sort(changed)
	if want := []string{"admission"}; !slices.Equal(changed, want) {
		t.Errorf("the recovery changed %v, want only the seal it leaves, %v", changed, want)
	}

	// AN OPERATOR'S SEAL, which `billet local up` does not clear.
	db, err = state.OpenAdmin(t.Context(), f.stateDir)
	if err != nil {
		t.Fatalf("OpenAdmin: %v", err)
	}
	defer func() { _ = db.Close() }()
	seal, err := db.Admission(t.Context())
	if err != nil {
		t.Fatalf("Admission: %v", err)
	}
	if seal.Mode != state.AdmissionSealed || seal.Provenance != state.ProvenanceOperator || seal.Reason == "" {
		t.Errorf("the recovered ledger's admission is %+v, want an operator's seal", seal)
	}

	// THE ONE REPLACED IS KEPT, so the host has more room only once it is removed.
	if kept, err := os.Stat(supersededLedgerIn(t, f.stateDir)); err != nil || kept.Size() < before.size {
		t.Errorf("the ledger replaced: %v, %v; want it kept whole", kept, err)
	}
}
