package state

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A STANDBY, THE UPGRADE PROBE AND AN OPERATOR'S OPEN OF A POSTGRESQL LEDGER BOUND TO ANOTHER DEPLOYMENT ARE EACH
// REFUSED BEFORE THEY ARE HANDED BACK (#2392): none announces itself ready, or acts, against another deployment's
// ledger; the same opens of a ledger bound to their own deployment succeed.
func TestPostgresHandlesRefuseAnotherDeploymentsLedger(t *testing.T) {
	dsn := requirePostgres(t)
	ctx := t.Context()

	binder := t.TempDir()

	db, err := OpenPostgres(ctx, binder, dsn)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}

	if _, err := db.ClaimController(ctx, "binder", "fedcba9876543210fedcba9876543210"); err != nil {
		t.Fatalf("ClaimController: %v", err)
	}

	// THE BINDER STAYS OPEN, holding the controller exclusion, so an operator's open verifies rather than migrates.
	t.Cleanup(func() { _ = db.Close() })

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
	if _, err := AdoptDeploymentID(own, "fedcba9876543210fedcba9876543210"); err != nil {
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
// wait re-reads the binding each round rather than waiting on until a promotion would refuse.
func TestAPostgresStandbyStopsWaitingBesideAnotherDeployment(t *testing.T) {
	dsn := requirePostgresSchema(t, "await")
	ctx := t.Context()

	standbyDir := t.TempDir()

	own, err := DeploymentID(standbyDir)
	if err != nil {
		t.Fatalf("DeploymentID: %v", err)
	}

	// THE HOLDER MIGRATES AND HOLDS THE EXCLUSION, the ledger unbound.
	holder, err := OpenPostgres(ctx, t.TempDir(), dsn)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}

	t.Cleanup(func() { _ = holder.Close() })

	standby, err := OpenPostgresStandby(ctx, standbyDir, dsn)
	if err != nil {
		t.Fatalf("a standby beside an unbound ledger: %v", err)
	}

	t.Cleanup(func() { _ = standby.Close() })

	if _, err := holder.ClaimController(ctx, "holder", "fedcba9876543210fedcba9876543210"); err != nil {
		t.Fatalf("ClaimController: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	if _, err := standby.AwaitController(waitCtx, "standby", own, nil); !errors.Is(err, ErrForeignLedger) {
		t.Errorf("the standby's wait once another deployment bound the ledger: %v; want ErrForeignLedger", err)
	}
}
