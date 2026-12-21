package state_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// otherDeployment is a deployment no test directory mints.
const otherDeployment = "fedcba9876543210fedcba9876543210"

// bindTo gives dir its own identity, opens its ledger without migrating it past through, binds it to deployment
// ("" for dir's own) as a controller's claim does, and closes it.
func bindTo(t *testing.T, dir string, through int, deployment string) {
	t.Helper()

	db, err := state.Open(t.Context(), dir, state.WithSchemaThrough(through))
	if err != nil {
		t.Fatalf("open to bind: %v", err)
	}

	// THE PROCESS'S OWN IDENTITY, as every host that serves a ledger has.
	own, err := state.DeploymentID(dir)
	if err != nil {
		t.Fatalf("DeploymentID: %v", err)
	}

	if deployment == "" {
		deployment = own
	}

	if _, err := db.ClaimController(t.Context(), "binder", deployment); err != nil {
		t.Fatalf("ClaimController: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// newest is the highest version dir's ledger has applied.
func newest(t *testing.T, dir string) int {
	t.Helper()

	applied, err := state.PeekMigrations(t.Context(), state.LedgerPath(dir))
	if err != nil {
		t.Fatalf("PeekMigrations: %v", err)
	}

	top := 0
	for _, m := range applied {
		top = max(top, m.Version)
	}

	return top
}

// A LEDGER BOUND TO ANOTHER DEPLOYMENT IS NEVER MIGRATED (#2392): one migration behind, bound to another deployment
// than the identity directory's, it is refused by the control plane's open and an operator's, its schema left
// where it was; bound to its own deployment, or unbound, the same open migrates it.
func TestALedgerBoundToAnotherIsNeverMigrated(t *testing.T) {
	t.Parallel()

	behind := state.LatestSchemaVersion() - 1

	for what, open := range map[string]func(ctx context.Context, dir string) (*state.DB, error){
		"the control plane's open": func(ctx context.Context, dir string) (*state.DB, error) {
			return state.Open(ctx, dir)
		},
		"an operator's open": func(ctx context.Context, dir string) (*state.DB, error) {
			return state.OpenAdmin(ctx, dir)
		},
		"the maintenance open": func(ctx context.Context, dir string) (*state.DB, error) {
			return state.OpenMaintenance(ctx, dir)
		},
	} {
		dir := ledgertest.DirOneBehind(t)
		bindTo(t, dir, behind, otherDeployment)

		db, err := open(t.Context(), dir)
		if err == nil {
			_ = db.Close()
		}

		if !errors.Is(err, state.ErrForeignLedger) {
			t.Errorf("%s of a ledger bound to another: %v; want ErrForeignLedger", what, err)
		}

		if got := newest(t, dir); got != behind {
			t.Errorf("%s of a ledger bound to another migrated it to %d; want it left at %d", what, got, behind)
		}

		for label, bound := range map[string]string{"its own": "", "none": "-"} {
			dir := ledgertest.DirOneBehind(t)
			if bound != "-" {
				bindTo(t, dir, behind, bound)
			} else if _, err := state.DeploymentID(dir); err != nil {
				t.Fatalf("DeploymentID: %v", err)
			}

			db, err := open(t.Context(), dir)
			if err != nil {
				t.Errorf("%s of a ledger bound to %s: %v", what, label, err)

				continue
			}

			_ = db.Close()

			if got := newest(t, dir); got != state.LatestSchemaVersion() {
				t.Errorf("%s of a ledger bound to %s left it at %d; want it migrated", what, label, got)
			}
		}
	}
}

// A HANDLE THAT MIGRATES NOTHING IS REFUSED BEFORE IT IS HANDED BACK (#2392): an inspection, and an operator's open
// while a controller holds the directory (which verifies rather than migrates), of a ledger bound to another
// deployment each refuse, so nothing reports or acts against it; bound to their own, each opens.
func TestAHandleThatMigratesNothingRefusesAnotherDeploymentsLedger(t *testing.T) {
	t.Parallel()

	for _, bound := range []string{otherDeployment, ""} {
		// AN INSPECTION.
		dir := ledgertest.Dir(t)
		bindTo(t, dir, 0, bound)

		db, err := state.OpenInspect(t.Context(), dir)
		if err == nil {
			_ = db.Close()
		}

		if foreign := bound != ""; errors.Is(err, state.ErrForeignLedger) != foreign || (!foreign && err != nil) {
			t.Errorf("an inspection of a ledger bound to %q: %v", bound, err)
		}

		// AN OPERATOR'S OPEN WHILE A CONTROLLER HOLDS THE DIRECTORY: the controller binds the ledger as it holds it.
		dir = ledgertest.Dir(t)

		own, err := state.DeploymentID(dir)
		if err != nil {
			t.Fatalf("DeploymentID: %v", err)
		}

		holder, err := state.Open(t.Context(), dir)
		if err != nil {
			t.Fatalf("the controller's open: %v", err)
		}

		binding := bound
		if binding == "" {
			binding = own
		}

		if _, err := holder.ClaimController(t.Context(), "holder", binding); err != nil {
			t.Fatalf("ClaimController: %v", err)
		}

		db, err = state.OpenAdmin(t.Context(), dir)
		if err == nil {
			_ = db.Close()
		}

		if foreign := bound != ""; errors.Is(err, state.ErrForeignLedger) != foreign || (!foreign && err != nil) {
			t.Errorf("an operator's open beside a controller, the ledger bound to %q: %v", bound, err)
		}

		_ = holder.Close()
	}
}

// A LEDGER FROM BEFORE THE BINDING EXISTED STILL OPENS AND MIGRATES (#2392): its applied set lacks the binding's
// migration, so it is unbound, and the binding is never read from a table it does not have.
func TestALedgerFromBeforeTheBindingStillMigrates(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	db, err := state.Open(t.Context(), dir, state.WithSchemaThrough(44))
	if err != nil {
		t.Fatalf("open through migration 44: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if _, err := state.DeploymentID(dir); err != nil {
		t.Fatalf("DeploymentID: %v", err)
	}

	db, err = state.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("open a ledger from before the binding: %v", err)
	}

	_ = db.Close()

	if got := newest(t, dir); got != state.LatestSchemaVersion() {
		t.Errorf("a ledger from before the binding was left at %d; want it migrated", got)
	}
}

// A HANDLE OPENED WHILE THE LEDGER WAS UNBOUND IS REFUSED ONCE ANOTHER DEPLOYMENT'S CLAIM BINDS IT (#2392): an
// operator's handle beside a controller re-reads the binding in every transaction, read or write.
func TestAnUnboundOpenIsRefusedOnceAnotherDeploymentBindsTheLedger(t *testing.T) {
	t.Parallel()

	dir := ledgertest.Dir(t)
	if _, err := state.DeploymentID(dir); err != nil {
		t.Fatalf("DeploymentID: %v", err)
	}

	holder, err := state.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("the controller's open: %v", err)
	}

	t.Cleanup(func() { _ = holder.Close() })

	operator, err := state.OpenAdmin(t.Context(), dir)
	if err != nil {
		t.Fatalf("an operator's open beside the controller, the ledger unbound: %v", err)
	}

	t.Cleanup(func() { _ = operator.Close() })

	if _, err := holder.ClaimController(t.Context(), "holder", otherDeployment); err != nil {
		t.Fatalf("ClaimController: %v", err)
	}

	if _, err := operator.DeploymentBinding(t.Context()); !errors.Is(err, state.ErrForeignLedger) {
		t.Errorf("a read through the operator's handle once another deployment bound the ledger: %v; want "+
			"ErrForeignLedger", err)
	}

	wrote := false

	if err := operator.Tx(t.Context(), func(*sql.Tx) error {
		wrote = true

		return nil
	}); !errors.Is(err, state.ErrForeignLedger) || wrote {
		t.Errorf("a write through the operator's handle once another deployment bound the ledger: %v, ran %t; want "+
			"ErrForeignLedger before it ran", err, wrote)
	}
}
