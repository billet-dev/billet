package deployarchive

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/state"
)

// A RESTORED LEDGER SAYS WHEN ITS BACKUP WAS TAKEN (#1465): a restore records the archive's time
// beside the ledger it put back, before it publishes anything, so a destructive request the ledger
// held then is never replayed as if current; and a run interrupted once it published has recorded
// it.
func TestARestoredLedgerSaysWhenItsBackupWasTaken(t *testing.T) {
	t.Parallel()

	src := newDeployment(t)
	dest := filepath.Join(t.TempDir(), "backup")
	taken := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)

	backupToAt(t, src, dest, taken)

	a, err := Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	tgt := newTarget(t, src.github)

	if _, found, err := state.RestoredFrom(tgt.StateDir); err != nil || found {
		t.Fatalf("before the restore: RestoredFrom = %t, %v; want none", found, err)
	}

	restoreInto(t, a, tgt)

	if at, found, err := state.RestoredFrom(tgt.StateDir); err != nil || !found || !at.Equal(taken) {
		t.Fatalf("after the restore: RestoredFrom = %v, %t, %v; want %v", at, found, err, taken)
	}

	// INTERRUPTED ONCE PUBLISHED, it has recorded it, still fenced.
	again := newTarget(t, src.github)

	prev := onPublished
	onPublished = func() error { return errStopHere }

	t.Cleanup(func() { onPublished = prev })

	if _, err := execute(t, a, again); !errors.Is(err, errStopHere) {
		t.Fatalf("the staged late failure did not happen: %v", err)
	}

	if _, err := os.Lstat(state.MaintenanceFencePath(again.StateDir)); err != nil {
		t.Fatalf("the interrupted run left the ledger unfenced: %v", err)
	}

	if at, found, err := state.RestoredFrom(again.StateDir); err != nil || !found || !at.Equal(taken) {
		t.Errorf("an interrupted restore: RestoredFrom = %v, %t, %v; want %v", at, found, err, taken)
	}
}
