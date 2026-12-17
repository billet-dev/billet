package state

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// removalRow is one home removal a test records, and what a hold must leave of it.
type removalRow struct {
	id, backend, state, phase string
}

// openRemovals is a removal in every phase on each backend, beside one finished and one abandoned:
// a hold abandons the first four and leaves the last two as they were.
var openRemovals = []removalRow{
	{"admitted", "efs", "removing", "admitted"},
	{"emptied", "efs", "removing", "emptied"},
	{"deleting", "efs", "removing", "deleting"},
	{"cephfs", "cephfs", "removing", "admitted"},
	{"removed", "efs", "removed", "deleting"},
	{"abandoned", "efs", "abandoned", "admitted"},
}

// recordRemovals writes openRemovals into db, each its own owner's.
func recordRemovals(t *testing.T, db *DB) {
	t.Helper()

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for i, r := range openRemovals {
			finished := ""
			if r.state != "removing" {
				finished = "2026-12-01T00:00:00.000000000Z"
			}

			if _, err := tx.ExecContext(t.Context(), `INSERT INTO home_removals (id, org_id, user_id, backend,
				place, requested_by, requested_at, state, detail, finished_at, target, phase, attempted_until)
				VALUES ($1, 7, $2, $3, 'efs us-west-2 fs-0123456789abcdef0', 'operator ana',
				'2026-12-01T00:00:00.000000000Z', $4, 'as it was', $5, 'fsap-0123456789abcdef1', $6,
				'2026-12-01T00:02:00.000000000Z')`,
				r.id, i+1, r.backend, r.state, finished, r.phase); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("record the removals: %v", err)
	}
}

// assertHeld reads every removal back through q: the four open abandoned by the hold at now, in its
// words, and the two finished untouched.
func assertHeld(t *testing.T, q Querier, now time.Time) {
	t.Helper()

	rows, err := q.QueryContext(t.Context(), `SELECT id, state, detail, finished_at FROM home_removals ORDER BY id`)
	if err != nil {
		t.Fatalf("read the removals: %v", err)
	}

	defer func() { _ = rows.Close() }()

	got := map[string][3]string{}

	for rows.Next() {
		var id, st, detail, finished string
		if err := rows.Scan(&id, &st, &detail, &finished); err != nil {
			t.Fatalf("scan: %v", err)
		}

		got[id] = [3]string{st, detail, finished}
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}

	for _, r := range openRemovals {
		row := got[r.id]

		switch r.state {
		case "removing":
			if row[0] != "abandoned" || row[1] != HoldDetail(now) || row[2] != now.UTC().Format(holdTimeFormat) {
				t.Errorf("open removal %s reads %v after the hold, want it abandoned at %v in the hold's words",
					r.id, row, now)
			}
		default:
			if row[0] != r.state || row[1] != "as it was" || row[2] != "2026-12-01T00:00:00.000000000Z" {
				t.Errorf("finished removal %s reads %v after the hold, want it as it was", r.id, row)
			}
		}
	}
}

// A RESTORE HOLDS EVERY OPEN HOME REMOVAL OF THE SQLITE LEDGER IT PUT BACK (#1465), in every phase and
// on each backend, and touches nothing else: through the file, as an archive's copy in rollback mode
// is, read back through a fresh open, leaving nothing beside it; a ledger in WAL mode is refused
// untouched; a second hold holds none; and a ledger without the table holds none.
func TestARestoreHoldsEveryOpenRemovalOfTheLedgerItPutBack(t *testing.T) {
	t.Parallel()

	dir := seededDir(t)

	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	recordRemovals(t, db)

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	now := time.Date(2026, 12, 16, 12, 0, 0, 123456789, time.UTC)

	if _, err := HoldRestoredHomeRemovals(t.Context(), LedgerPath(dir), now); err == nil ||
		!strings.Contains(err.Error(), "WAL mode") {
		t.Fatalf("a hold of a ledger in WAL mode: %v, want it refused", err)
	}

	rollback, err := sql.Open("sqlite", dsn(LedgerPath(dir)))
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	defer func() { _ = rollback.Close() }()

	if _, err := rollback.ExecContext(t.Context(), "PRAGMA journal_mode=DELETE"); err != nil {
		t.Fatalf("rollback mode: %v", err)
	}

	var stillOpen int
	if err := rollback.QueryRowContext(t.Context(),
		`SELECT count(*) FROM home_removals WHERE state = 'removing'`).Scan(&stillOpen); err != nil || stillOpen != 4 {
		t.Fatalf("the refused hold left %d open (%v), want the four untouched", stillOpen, err)
	}

	held, err := HoldRestoredHomeRemovals(t.Context(), LedgerPath(dir), now)
	if err != nil || held != 4 {
		t.Fatalf("HoldRestoredHomeRemovals = %d, %v; want the four open held", held, err)
	}

	assertHeld(t, rollback, now)

	for _, sidecar := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(LedgerPath(dir) + sidecar); err == nil {
			t.Errorf("%s is beside the ledger after the hold", sidecar)
		}
	}

	if again, err := HoldRestoredHomeRemovals(t.Context(), LedgerPath(dir), now.Add(time.Hour)); err != nil ||
		again != 0 {
		t.Errorf("a second hold = %d, %v; want none held", again, err)
	}

	assertHeld(t, rollback, now)

	// AN ARCHIVE OLDER THAN THE TABLE holds none and is not refused.
	older := filepath.Join(t.TempDir(), "billet.db")

	plain, err := sql.Open("sqlite", dsn(older))
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	if _, err := plain.ExecContext(t.Context(), "CREATE TABLE leases (id TEXT)"); err != nil {
		t.Fatalf("create: %v", err)
	}

	if err := plain.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if n, err := HoldRestoredHomeRemovals(t.Context(), older, now); err != nil || n != 0 {
		t.Errorf("a ledger without home_removals: %d, %v; want none held", n, err)
	}
}

// A RECOVERY HOLDS ON THE HANDLE IT OPENED TO SEAL, the same way.
func TestARecoveryHoldsEveryOpenRemovalOnItsHandle(t *testing.T) {
	t.Parallel()

	db, err := Open(t.Context(), seededDir(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	recordRemovals(t, db)

	now := time.Date(2026, 12, 16, 12, 0, 0, 5, time.UTC)

	if held, err := db.HoldRestoredHomeRemovals(t.Context(), now); err != nil || held != 4 {
		t.Fatalf("HoldRestoredHomeRemovals = %d, %v; want the four open held", held, err)
	}

	if err := db.View(t.Context(), func(q Querier) error {
		assertHeld(t, q, now)

		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// AND ON POSTGRESQL, through the database a restore put the ledger back into.
func TestARestoreHoldsEveryOpenRemovalOfAPostgresLedger(t *testing.T) {
	t.Parallel()

	dsn := requirePostgres(t)

	db, err := OpenPostgres(t.Context(), t.TempDir(), dsn)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}

	recordRemovals(t, db)

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	now := time.Date(2026, 12, 16, 12, 0, 0, 77, time.UTC)

	held, err := HoldRestoredPostgresHomeRemovals(t.Context(), dsn, now)
	if err != nil || held != 4 {
		t.Fatalf("HoldRestoredPostgresHomeRemovals = %d, %v; want the four open held", held, err)
	}

	check, err := OpenPostgres(t.Context(), t.TempDir(), dsn)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}

	t.Cleanup(func() { _ = check.Close() })

	if err := check.View(t.Context(), func(q Querier) error {
		assertHeld(t, q, now)

		return nil
	}); err != nil {
		t.Fatal(fmt.Errorf("read back: %w", err))
	}
}
