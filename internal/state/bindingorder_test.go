package state

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// A REFUSED MIGRATION APPLIES NOTHING (#2392): the binding is held against the identity before any numbered
// migration's statements run, not rolled back after them; a ledger bound to its own deployment is migrated through
// the same path. Not parallel: the side-effect seam is package state.
func TestARefusedMigrationRunsNoMigrationStatement(t *testing.T) {
	for _, foreign := range []bool{true, false} {
		dir := seededDirOneBehind(t)

		own, err := DeploymentID(dir)
		if err != nil {
			t.Fatalf("DeploymentID: %v", err)
		}

		db, err := Open(t.Context(), dir, WithSchemaThrough(LatestSchemaVersion()-1))
		if err != nil {
			t.Fatalf("open one behind: %v", err)
		}

		if foreign {
			bindRaw(t, db)
		} else if _, err := db.ClaimController(t.Context(), "binder", own); err != nil {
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
	dir := seededDirOneBehind(t)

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

	dir := seededDirOneBehind(t)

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

// rawBound is the deployment bindRaw binds a ledger to.
const rawBound = "fedcba9876543210fedcba9876543210"

// bindRaw writes rawBound's binding through db as that deployment's controller's claim would have, without a claim
// of db's own: the binding a process sees appear when another deployment first claims a shared ledger.
func bindRaw(t *testing.T, db *DB) {
	t.Helper()

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		return WriteQueries(tx).BindDeployment(t.Context(), ledgerdb.BindDeploymentParams{
			DeploymentID: rawBound,
			BoundAt:      time.Now().UTC().Format(time.RFC3339Nano),
		})
	}); err != nil {
		t.Fatalf("bind the ledger to %s: %v", rawBound, err)
	}
}

// AN OPERATOR'S HANDLE BESIDE A CONTROLLER VERIFIES RATHER THAN MIGRATES, AND IS REFUSED FROM ITS OPEN AND IN EVERY
// TRANSACTION ONCE ANOTHER DEPLOYMENT HAS BOUND THE LEDGER (#2392): bound before it opens, the open refuses; bound
// after, its reads and writes refuse, a write before its callback runs.
func TestAnOperatorBesideAControllerRefusesAnotherDeploymentsLedger(t *testing.T) {
	t.Parallel()

	for _, when := range []string{"before its open", "after its open"} {
		dir := seededDir(t)
		if _, err := DeploymentID(dir); err != nil {
			t.Fatalf("DeploymentID: %v", err)
		}

		holder, err := Open(t.Context(), dir)
		if err != nil {
			t.Fatalf("the controller's open: %v", err)
		}

		t.Cleanup(func() { _ = holder.Close() })

		if when == "before its open" {
			bindRaw(t, holder)

			db, err := OpenAdmin(t.Context(), dir)
			if err == nil {
				_ = db.Close()
			}

			if !errors.Is(err, ErrForeignLedger) {
				t.Errorf("an operator's open beside a controller, the ledger bound to another: %v", err)
			}

			continue
		}

		operator, err := OpenAdmin(t.Context(), dir)
		if err != nil {
			t.Fatalf("an operator's open beside a controller, the ledger unbound: %v", err)
		}

		t.Cleanup(func() { _ = operator.Close() })

		bindRaw(t, holder)

		if _, err := operator.DeploymentBinding(t.Context()); !errors.Is(err, ErrForeignLedger) {
			t.Errorf("a read through the operator's handle once another deployment bound the ledger: %v", err)
		}

		wrote := false

		if err := operator.Tx(t.Context(), func(*sql.Tx) error {
			wrote = true

			return nil
		}); !errors.Is(err, ErrForeignLedger) || wrote {
			t.Errorf("a write through the operator's handle once another deployment bound the ledger: %v, ran %t",
				err, wrote)
		}
	}
}

// A HANDLE THAT OPENED WITH NO IDENTITY IS HELD TO THE ONE ITS CALLER ESTABLISHES (#2392): once VerifyDeploymentBinding
// has said which deployment it is, another deployment's later binding is refused in its transactions.
func TestAnIdentityEstablishedAfterTheOpenIsHeld(t *testing.T) {
	t.Parallel()

	dir := seededDir(t)

	holder, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("the controller's open: %v", err)
	}

	t.Cleanup(func() { _ = holder.Close() })

	operator, err := OpenAdmin(t.Context(), dir)
	if err != nil {
		t.Fatalf("an operator's open with no identity: %v", err)
	}

	t.Cleanup(func() { _ = operator.Close() })

	if err := operator.VerifyDeploymentBinding(t.Context(), "0123456789abcdef0123456789abcdef"); err != nil {
		t.Fatalf("VerifyDeploymentBinding of an unbound ledger: %v", err)
	}

	bindRaw(t, holder)

	if _, err := operator.DeploymentBinding(t.Context()); !errors.Is(err, ErrForeignLedger) {
		t.Errorf("a read once another deployment bound the ledger, the identity established after the open: %v", err)
	}
}

// A CLAIM NAMING ANOTHER DEPLOYMENT THAN ITS HANDLE OPENED AS CHANGES NOTHING (#2392): neither the binding nor the
// exclusion, whatever the ledger holds.
func TestAClaimMustBeTheHandlesOwnDeployment(t *testing.T) {
	t.Parallel()

	dir := seededDir(t)
	if _, err := DeploymentID(dir); err != nil {
		t.Fatalf("DeploymentID: %v", err)
	}

	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.ClaimController(t.Context(), "holder", "fedcba9876543210fedcba9876543210"); err == nil {
		t.Fatal("a claim naming another deployment = nil; want it refused")
	}

	if bound, err := db.DeploymentBinding(t.Context()); err != nil || bound != "" {
		t.Errorf("the binding after a refused claim: %q, %v; want none", bound, err)
	}
}

// THE CATALOGUE DECIDES WHETHER A LEDGER IS BOUND, NOT ITS HISTORY (#2392): a ledger bound to another deployment whose
// record of migration 45 is gone, as a partial restore can leave it, is still refused before any migration runs.
// Not parallel: the side-effect seam is package state.
func TestABindingIsReadWhateverTheHistorySays(t *testing.T) {
	dir := seededDir(t)
	if _, err := DeploymentID(dir); err != nil {
		t.Fatalf("DeploymentID: %v", err)
	}

	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	bindRaw(t, db)

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "DELETE FROM schema_migrations WHERE version = 45")

		return err
	}); err != nil {
		t.Fatalf("forget migration 45: %v", err)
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

	if !errors.Is(openErr, ErrForeignLedger) || slices.Contains(ops, "apply") {
		t.Errorf("a bound ledger whose history lacks migration 45: %v, side effects %v; want ErrForeignLedger and "+
			"nothing applied", openErr, ops)
	}
}

// SQLITE'S CATALOGUE IS READ BY ITS OWN RULE FOR A NAME (#2392): a binding table spelled in another case is the one
// the binding's read resolves to, so it is found.
func TestASQLiteBindingTableIsFoundInAnyCase(t *testing.T) {
	t.Parallel()

	db, err := Open(t.Context(), seededDir(t))
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		// SQLITE REFUSES A RENAME TO THE SAME NAME IN ANOTHER CASE, its names folding case, so the table is made again
		// under that spelling, as a ledger rebuilt by hand could hold it.
		if _, err := tx.ExecContext(t.Context(), "DROP TABLE deployment_binding"); err != nil {
			return err
		}

		_, err := tx.ExecContext(t.Context(), "CREATE TABLE Deployment_Binding (deployment_id TEXT, bound_at TEXT)")

		return err
	}); err != nil {
		t.Fatalf("rename the binding table: %v", err)
	}

	if exists, err := db.backend.bindingTableExists(t.Context(), db.bareReader()); err != nil || !exists {
		t.Errorf("bindingTableExists of Deployment_Binding = %t, %v; want it found", exists, err)
	}
}

// A CONFIGURED DEPLOYMENT HOLDS THE OPEN WHERE THE IDENTITY DIRECTORY HOLDS NONE (#2392, #2367): a fresh host's
// operator open, configured as one deployment, of a ledger one migration behind that another deployment bound, is
// refused with nothing applied; and an identity directory holding another than the configured one is refused at the
// open. Not parallel: the side-effect seam is package state.
func TestAConfiguredDeploymentHoldsAnOpenWithNoIdentity(t *testing.T) {
	const configured = "0123456789abcdef0123456789abcdef"

	dir := seededDirOneBehind(t)

	db, err := Open(t.Context(), dir, WithSchemaThrough(LatestSchemaVersion()-1))
	if err != nil {
		t.Fatalf("open one behind: %v", err)
	}

	bindRaw(t, db)

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if err := os.Remove(filepath.Join(dir, deploymentIDFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remove the identity: %v", err)
	}

	var openErr error

	ops := sideEffects(t, func() {
		db, openErr = OpenAdmin(t.Context(), dir, WithServerDeployment(configured))
		if openErr == nil {
			_ = db.Close()
		}
	})

	if !errors.Is(openErr, ErrForeignLedger) || slices.Contains(ops, "apply") {
		t.Errorf("a fresh host's open configured as %s, the ledger bound to another: %v, side effects %v; want "+
			"ErrForeignLedger and nothing applied", configured, openErr, ops)
	}

	// AN IDENTITY DIRECTORY HOLDING ANOTHER THAN THE CONFIGURED ONE.
	other := t.TempDir()
	if _, err := DeploymentID(other); err != nil {
		t.Fatalf("DeploymentID: %v", err)
	}

	if db, err := Open(t.Context(), other, WithServerDeployment(configured)); !errors.Is(err, ErrDeploymentIDMismatch) {
		if err == nil {
			_ = db.Close()
		}

		t.Errorf("an open whose identity directory holds another than the configured deployment: %v; want "+
			"ErrDeploymentIDMismatch", err)
	}
}

// A SNAPSHOT OF ANOTHER DEPLOYMENT'S LEDGER IS NOT KEPT (#2399), bound after the handle opened: before the copy was
// asked for, or as it was, when what the copy holds is what decides.
func TestASnapshotOfAnotherDeploymentsLedgerIsNotKept(t *testing.T) {
	t.Parallel()

	for _, during := range []bool{false, true} {
		dir := t.TempDir()

		if _, err := DeploymentID(dir); err != nil {
			t.Fatalf("DeploymentID: %v", err)
		}

		be := &hookedBackend{sqliteBackend: newSQLiteBackend(dir)}
		db := besideAController(t, dir, be)

		if during {
			be.atSnapshot = func() { bindRaw(t, db) }
		} else {
			bindRaw(t, db)
		}

		to := filepath.Join(t.TempDir(), "snapshot.db")
		if err := db.SnapshotInto(t.Context(), to); !errors.Is(err, ErrForeignLedger) {
			t.Errorf("bound during the copy %v: SnapshotInto: %v, want it refused", during, err)
		}

		if _, err := os.Lstat(to); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("bound during the copy %v: the snapshot was kept (%v)", during, err)
		}
	}
}

// A SNAPSHOT IS JUDGED BY WHAT IT HOLDS, not by the ledger it was taken from: one taken while the ledger was unbound is
// kept, alone, though another deployment binds the ledger before it is judged; and one gone by then is an error, never
// a file made in its place.
func TestASnapshotIsJudgedByItsOwnBinding(t *testing.T) {
	t.Parallel()

	for _, gone := range []bool{false, true} {
		dir := t.TempDir()

		if _, err := DeploymentID(dir); err != nil {
			t.Fatalf("DeploymentID: %v", err)
		}

		be := &hookedBackend{sqliteBackend: newSQLiteBackend(dir)}
		db := besideAController(t, dir, be)
		to := filepath.Join(t.TempDir(), "snapshot.db")
		copied := false

		be.atCompare = func() error {
			be.atCompare = nil

			_, err := os.Lstat(to)
			copied = err == nil

			if gone {
				if err := os.Remove(to); err != nil {
					t.Errorf("remove the copy: %v", err)
				}
			} else {
				bindRaw(t, db)
			}

			return be.unreplaced()
		}

		err := db.SnapshotInto(t.Context(), to)

		if !copied {
			t.Fatal("the ledger was compared before the copy was made; the test stages nothing")
		}

		// The binding's own read is what refuses it, not a later step that also finds no file.
		if (err != nil) != gone || gone && !strings.Contains(err.Error(), "bound could not be told") {
			t.Errorf("the copy gone %v: SnapshotInto: %v", gone, err)
		}

		want := 1
		if gone {
			want = 0
		}

		if beside, err := os.ReadDir(filepath.Dir(to)); err != nil || len(beside) != want {
			t.Errorf("the copy gone %v: its directory holds %v, %v, want %d file", gone, beside, err, want)
		}
	}
}
