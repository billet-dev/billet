package state

import (
	"errors"
	"slices"
	"testing"
)

// A REFUSED MIGRATION APPLIES NOTHING (#2392): the binding is held against the identity before any numbered
// migration's statements run, not rolled back after them; a ledger bound to its own deployment is migrated through
// the same path. Not parallel: the side-effect seam is package state.
func TestARefusedMigrationRunsNoMigrationStatement(t *testing.T) {
	for _, foreign := range []bool{true, false} {
		dir := t.TempDir()

		own, err := DeploymentID(dir)
		if err != nil {
			t.Fatalf("DeploymentID: %v", err)
		}

		db, err := Open(t.Context(), dir, WithSchemaThrough(LatestSchemaVersion()-1))
		if err != nil {
			t.Fatalf("open one behind: %v", err)
		}

		bound := own
		if foreign {
			bound = "fedcba9876543210fedcba9876543210"
		}

		if _, err := db.ClaimController(t.Context(), "binder", bound); err != nil {
			t.Fatalf("ClaimController: %v", err)
		}

		if err := db.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}

		var openErr error

		ops := sideEffects(t, func() {
			db, openErr = Open(t.Context(), dir)
			if openErr == nil {
				_ = db.Close()
			}
		})

		switch applied := slices.Contains(ops, "apply"); {
		case foreign && (!errors.Is(openErr, ErrForeignLedger) || applied):
			t.Errorf("a ledger bound to another: %v, side effects %v; want ErrForeignLedger and no migration applied",
				openErr, ops)
		case !foreign && (openErr != nil || !applied):
			t.Errorf("a ledger bound to its own: %v, side effects %v; want the newest migration applied", openErr, ops)
		}
	}
}
