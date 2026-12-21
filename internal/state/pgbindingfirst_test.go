package state

import (
	"context"
	"errors"
	"testing"
	"time"
)

// pgOther is the deployment the PostgreSQL tests' other controller is.
const pgOther = "fedcba9876543210fedcba9876543210"

// otherController opens dsn's ledger as pgOther's control plane, from an identity directory of its own, holding the
// controller exclusion until the test ends; it has not claimed, so the ledger is unbound until it does.
func otherController(t *testing.T, dsn DSN) *DB {
	t.Helper()

	dir := t.TempDir()
	if _, err := AdoptDeploymentID(dir, pgOther); err != nil {
		t.Fatalf("AdoptDeploymentID: %v", err)
	}

	db, err := OpenPostgres(t.Context(), dir, dsn)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	return db
}

// A STANDBY, THE UPGRADE PROBE, AN OPERATOR'S OPEN AND A COMPLETION OF A POSTGRESQL LEDGER BOUND TO ANOTHER
// DEPLOYMENT ARE EACH REFUSED BEFORE THEY ARE HANDED BACK (#2392): none announces itself ready, or acts, against
// another deployment's ledger; the same opens as the ledger's own deployment succeed. The other deployment's
// controller stays open, holding the exclusion, so an operator's open verifies rather than migrates.
func TestPostgresHandlesRefuseAnotherDeploymentsLedger(t *testing.T) {
	dsn := requirePostgres(t)
	ctx := t.Context()

	binder := otherController(t, dsn)
	if _, err := binder.ClaimController(ctx, "binder", pgOther); err != nil {
		t.Fatalf("ClaimController: %v", err)
	}

	opens := map[string]func(ctx context.Context, dir string) (*DB, error){
		"a standby": func(ctx context.Context, dir string) (*DB, error) {
			return OpenPostgresStandby(ctx, dir, dsn)
		},
		"the upgrade probe": func(ctx context.Context, dir string) (*DB, error) {
			return OpenPostgresProbe(ctx, dir, dsn)
		},
		"an operator's open beside the controller": func(ctx context.Context, dir string) (*DB, error) {
			return OpenPostgresAdmin(ctx, dir, dsn)
		},
		"a completion": func(ctx context.Context, dir string) (*DB, error) {
			return OpenPostgresCompletion(ctx, dir, dsn)
		},
	}

	for what, open := range opens {
		dir := t.TempDir()
		if _, err := DeploymentID(dir); err != nil {
			t.Fatalf("DeploymentID: %v", err)
		}

		db, err := open(ctx, dir)
		if err == nil {
			_ = db.Close()
		}

		if !errors.Is(err, ErrForeignLedger) {
			t.Errorf("%s of a ledger bound to another: %v; want ErrForeignLedger", what, err)
		}
	}

	// ITS OWN: a directory holding the deployment the ledger is bound to opens each way.
	own := t.TempDir()
	if _, err := AdoptDeploymentID(own, pgOther); err != nil {
		t.Fatalf("AdoptDeploymentID: %v", err)
	}

	for what, open := range opens {
		db, err := open(ctx, own)
		if err != nil {
			t.Errorf("%s of a ledger bound to its own deployment: %v", what, err)

			continue
		}

		_ = db.Close()
	}
}

// A STANDBY THAT OPENED BESIDE AN UNBOUND LEDGER STOPS WAITING ONCE ANOTHER DEPLOYMENT'S CLAIM BINDS IT (#2392): its
// wait re-reads the binding each round, so a binding made after its first round is refused at the next.
func TestAPostgresStandbyStopsWaitingBesideAnotherDeployment(t *testing.T) {
	dsn := requirePostgresSchema(t, "await")
	ctx := t.Context()

	standbyDir := t.TempDir()

	own, err := DeploymentID(standbyDir)
	if err != nil {
		t.Fatalf("DeploymentID: %v", err)
	}

	holder := otherController(t, dsn)

	standby, err := OpenPostgresStandby(ctx, standbyDir, dsn)
	if err != nil {
		t.Fatalf("a standby beside an unbound ledger: %v", err)
	}

	t.Cleanup(func() { _ = standby.Close() })

	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	rounds := 0

	_, err = standby.AwaitController(waitCtx, "standby", own, func(ControllerClaim) {
		rounds++

		// AFTER THE FIRST ROUND, the other deployment's controller claims and binds.
		if rounds == 1 {
			if _, err := holder.ClaimController(ctx, "holder", pgOther); err != nil {
				t.Errorf("ClaimController: %v", err)
			}
		}
	})

	if !errors.Is(err, ErrForeignLedger) || rounds != 1 {
		t.Errorf("the standby's wait once another deployment bound the ledger after its first round: %v after %d "+
			"rounds; want ErrForeignLedger at the second", err, rounds)
	}
}

// A STANDBY PROMOTED ONTO A LEDGER ANOTHER DEPLOYMENT BOUND WHILE IT WAITED CLAIMS NOTHING (#2392): the promotion's
// migration holds the binding to the claim's own deployment inside its transaction, and the standby stays a
// standby.
func TestAPostgresPromotionOntoAnotherDeploymentsLedgerIsRefused(t *testing.T) {
	dsn := requirePostgresSchema(t, "promote")
	ctx := t.Context()

	standbyDir := t.TempDir()

	own, err := DeploymentID(standbyDir)
	if err != nil {
		t.Fatalf("DeploymentID: %v", err)
	}

	holder := otherController(t, dsn)

	standby, err := OpenPostgresStandby(ctx, standbyDir, dsn)
	if err != nil {
		t.Fatalf("a standby beside an unbound ledger: %v", err)
	}

	t.Cleanup(func() { _ = standby.Close() })

	// THE OTHER DEPLOYMENT BINDS, THEN GIVES THE EXCLUSION BACK, so the standby's next claim is a promotion.
	if _, err := holder.ClaimController(ctx, "holder", pgOther); err != nil {
		t.Fatalf("ClaimController: %v", err)
	}

	if err := holder.Close(); err != nil {
		t.Fatalf("close the other controller: %v", err)
	}

	if _, err := standby.ClaimController(ctx, "standby", own); !errors.Is(err, ErrForeignLedger) {
		t.Errorf("a promotion onto a ledger another deployment bound: %v; want ErrForeignLedger", err)
	}

	if !standby.standby.Load() || !standby.revalidate.Load() {
		t.Error("the refused promotion left the handle no longer a standby")
	}

	if _, err := standby.DeploymentBinding(ctx); !errors.Is(err, ErrForeignLedger) {
		t.Errorf("a read through the refused standby: %v; want ErrForeignLedger", err)
	}
}
