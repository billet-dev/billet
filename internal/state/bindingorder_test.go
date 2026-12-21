package state

import (
	"errors"
	"os"
	"path/filepath"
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

// AN IDENTITY THAT CANNOT BE READ STOPS A MIGRATING OPEN (#2392): a link to nothing at the identity's name is never a
// fresh host, so a ledger one migration behind is not migrated. Not parallel: the side-effect seam is package state.
func TestAnUnreadableIdentityStopsAMigratingOpen(t *testing.T) {
	dir := t.TempDir()

	db, err := Open(t.Context(), dir, WithSchemaThrough(LatestSchemaVersion()-1))
	if err != nil {
		t.Fatalf("open one behind: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	path := filepath.Join(dir, deploymentIDFile)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remove the identity: %v", err)
	}

	if err := os.Symlink(filepath.Join(dir, "gone"), path); err != nil {
		t.Fatalf("link the identity to nothing: %v", err)
	}

	var openErr error

	ops := sideEffects(t, func() {
		db, openErr = Open(t.Context(), dir)
		if openErr == nil {
			_ = db.Close()
		}
	})

	if openErr == nil || slices.Contains(ops, "apply") {
		t.Errorf("an open whose identity is a link to nothing: %v, side effects %v; want it refused, nothing applied",
			openErr, ops)
	}
}

// A PROMOTION'S CLAIM IS HELD TO THE IDENTITY ITS HANDLE OPENED WITH (#2392): a claim naming another deployment
// migrates nothing, and the ledger's binding is held to the claim's own deployment, never a file read again.
func TestAPromotionsClaimMustAgreeWithItsOpen(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	own, err := DeploymentID(dir)
	if err != nil {
		t.Fatalf("DeploymentID: %v", err)
	}

	db, err := Open(t.Context(), dir, WithSchemaThrough(LatestSchemaVersion()-1))
	if err != nil {
		t.Fatalf("open one behind: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	if moved, err := db.migrate(t.Context(), openMode{}, "fedcba9876543210fedcba9876543210"); err == nil ||
		moved != nil {
		t.Errorf("a promotion claiming another deployment: %v, moved %v; want it refused before anything moved", err,
			moved)
	}

	if moved, err := db.migrate(t.Context(), openMode{}, own); err != nil || moved == nil {
		t.Errorf("a promotion claiming its own deployment: %v, moved %v; want the newest migration applied", err, moved)
	}
}
