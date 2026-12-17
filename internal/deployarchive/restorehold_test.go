package deployarchive

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/state"
)

// heldPhases is an open removal in every phase on each backend, by its owner's user id, and one
// finished, whose user id is finishedOwner.
var heldPhases = map[int64]struct{ backend, phase string }{
	1: {"efs", "admitted"},
	2: {"efs", "emptied"},
	3: {"efs", "deleting"},
	4: {"cephfs", "admitted"},
}

const finishedOwner = 5

// recordOpenRemovals writes heldPhases and one finished removal into d's ledger before its backup.
func recordOpenRemovals(t *testing.T, d deployment) {
	t.Helper()

	db, err := state.Open(t.Context(), d.stateDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	defer func() { _ = db.Close() }()

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		insert := func(user int64, backend, st, phase, finished string) error {
			_, err := tx.ExecContext(t.Context(), `INSERT INTO home_removals (id, org_id, user_id, backend,
				place, requested_by, requested_at, state, detail, finished_at, target, phase, attempted_until)
				VALUES ($1, 7, $2, $3, 'efs us-west-2 fs-0123456789abcdef0', 'operator ana',
				'2026-12-01T00:00:00.000000000Z', $4, 'as it was', $5, 'fsap-0123456789abcdef1', $6, '')`,
				"removal-"+string(rune('0'+user)), user, backend, st, finished, phase)

			return err
		}

		for user, r := range heldPhases {
			if err := insert(user, r.backend, "removing", r.phase, ""); err != nil {
				return err
			}
		}

		return insert(finishedOwner, "efs", "removed", "deleting", "2026-12-01T00:00:00.000000000Z")
	}); err != nil {
		t.Fatalf("record the removals: %v", err)
	}
}

// heldRemoval is what a test reads of one owner's removal.
type heldRemoval struct {
	State, Detail, FinishedAt string
}

// removalsOf reads each owner's removal from the ledger in stateDir, as the first control plane to
// start on it would.
func removalsOf(t *testing.T, stateDir string) map[int64]heldRemoval {
	t.Helper()

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	defer func() { _ = db.Close() }()

	out := map[int64]heldRemoval{}

	if err := db.View(t.Context(), func(q state.Querier) error {
		rows, err := q.QueryContext(t.Context(), `SELECT user_id, state, detail, finished_at FROM home_removals
			WHERE org_id = 7 ORDER BY user_id`)
		if err != nil {
			return err
		}

		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				user int64
				r    heldRemoval
			)

			if err := rows.Scan(&user, &r.State, &r.Detail, &r.FinishedAt); err != nil {
				return err
			}

			if _, twice := out[user]; twice {
				t.Errorf("owner %d holds more than one removal", user)
			}

			out[user] = r
		}

		return rows.Err()
	}); err != nil {
		t.Fatalf("read the removals: %v", err)
	}

	if len(out) != len(heldPhases)+1 {
		t.Errorf("the ledger holds removals of %d owners, want %d", len(out), len(heldPhases)+1)
	}

	return out
}

// assertRemovalsHeld proves every removal the backup carried open is abandoned by a restore's hold,
// and the finished one is as it was.
func assertRemovalsHeld(t *testing.T, stateDir string) {
	t.Helper()

	got := removalsOf(t, stateDir)

	for user := range heldPhases {
		if r := got[user]; r.State != "abandoned" || !strings.HasPrefix(r.Detail, "held by a ledger restore at ") ||
			r.FinishedAt == "" {
			t.Errorf("owner %d's removal reads %+v after the restore, want it held", user, r)
		}
	}

	if r := got[finishedOwner]; r.State != "removed" || r.Detail != "as it was" {
		t.Errorf("the finished removal reads %+v after the restore, want it as it was", r)
	}
}

// A RESTORE HOLDS EVERY REMOVAL ITS LEDGER CARRIES OPEN, BEFORE THE PLANE CAN START (#1465): each may
// have been ended since in the ledger it replaced, so every one, in every phase and on each backend,
// is abandoned in the ledger put back before its fence lifts, and the restore says how many.
func TestARestoreHoldsEveryRemovalItsLedgerCarriesOpen(t *testing.T) {
	d := newDeployment(t)
	recordOpenRemovals(t, d)

	dest := filepath.Join(t.TempDir(), "archive")
	backupTo(t, d, dest)

	a, err := Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	tgt := newTarget(t, d.github)

	// THE FENCE IS UP AS THE HOLD BEGINS: nothing can start on the ledger before it.
	prev := onHold
	onHold = func() error {
		assertFenced(t, tgt.StateDir)

		return nil
	}

	t.Cleanup(func() { onHold = prev })

	res := restoreInto(t, a, tgt)
	if res.HeldRemovals != int64(len(heldPhases)) {
		t.Errorf("the restore says it held %d removals, want %d", res.HeldRemovals, len(heldPhases))
	}

	assertOpen(t, tgt.StateDir)
	assertRestored(t, d, tgt)
	assertRemovalsHeld(t, tgt.StateDir)
}

// A HOLD THAT FAILED LEAVES THE FENCE UP, AND A RE-RUN FINISHES IT RATHER THAN PLANNING AGAIN (#1465):
// the journal records the publication before the hold, and once a hold has written the ledger it no
// longer reads as the archive's, so a plan refuses it as a commissioned deployment's while
// FinishRestore holds what is still open and lifts the fence.
func TestAHoldThatFailedLeavesTheFenceUpAndARerunFinishesIt(t *testing.T) {
	d := newDeployment(t)
	recordOpenRemovals(t, d)

	dest := filepath.Join(t.TempDir(), "archive")
	backupTo(t, d, dest)

	a, err := Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	tgt := newTarget(t, d.github)

	prev := onHold
	onHold = func() error { return errStopHere }

	t.Cleanup(func() { onHold = prev })

	if _, err := execute(t, a, tgt); !errors.Is(err, errStopHere) {
		t.Fatalf("a restore whose hold failed: %v, want that failure", err)
	}

	assertFenced(t, tgt.StateDir)

	prog, err := InProgress(tgt.StateDir)
	if err != nil || !prog.IsFrom(RestoreFresh) || !prog.Published() {
		t.Fatalf("the journal reads %+v, %v; want this restore's, published", prog, err)
	}

	onHold = prev

	// THE HOLD WRITTEN, AND THE RUN LOST BEFORE ITS FENCE CAME DOWN.
	if n, err := state.HoldRestoredHomeRemovals(t.Context(), state.LedgerPath(tgt.StateDir),
		nowStub()); err != nil || n != int64(len(heldPhases)) {
		t.Fatalf("hold: %d, %v", n, err)
	}

	plan, err := PlanRestore(t.Context(), a, tgt)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}

	if len(plan.Refusals) == 0 {
		t.Fatal("a plan over a held ledger was not refused, so this test proves nothing of FinishRestore")
	}

	held, err := FinishRestore(t.Context(), Plan{Archive: a, Target: tgt, Intent: RestoreFresh})
	if err != nil || held != 0 {
		t.Fatalf("FinishRestore = %d, %v; want the fence lifted, nothing left to hold", held, err)
	}

	assertOpen(t, tgt.StateDir)
	assertRemovalsHeld(t, tgt.StateDir)

	if _, err := os.Lstat(JournalPath(tgt.StateDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the journal outlived the finished restore: %v", err)
	}

	if _, err := FinishRestore(t.Context(), Plan{Archive: a, Target: tgt, Intent: ReplaceLedger}); err == nil {
		t.Error("FinishRestore finished a recovery")
	}
}
