package alloc

import (
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/workspace"
)

const forgottenCompute = "fedcba9876543210fedcba9876543210"

var keysOwner = HomeOwner{Org: 9919, User: 583231}

// A KEY WITH NO RECORD IS OWED ITS REVOCATION ONLY WHERE NO CHARGED COMPUTE MAY HOLD IT (#1279): one whose
// compute the ledger never held is recorded, listed for revocation and marked revoked with no compute to
// prove; one whose compute is charged is could-not-tell and recorded nowhere; one already owed is left.
func TestAForgottenHomeKeyIsOwedAndAChargedComputesIsNot(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	_, charged := runningWorkspace(t, a, g, "charged")
	ctx := t.Context()
	forgotten := HomeKey{Compute: forgottenCompute, Entity: "e-forgotten"}
	running := HomeKey{Compute: charged.ID, Entity: "e-running"}

	want := func(what string, got HomeKeysJudged, err error) {
		t.Helper()

		if err != nil || !slices.Equal(got.Forgotten, []HomeKey{forgotten}) ||
			!slices.Equal(got.Uncertain, []HomeKey{running}) {
			t.Fatalf("%s = %+v, %v, want one forgotten and the charged compute's uncertain", what, got, err)
		}
	}

	got, err := a.JudgeHomeKeys(ctx, homePlace, []HomeKey{running, forgotten})
	want("JudgeHomeKeys", got, err)

	if n, err := a.OwedComputeHomes(ctx); err != nil || n != 0 {
		t.Fatalf("judging recorded %d keys, %v", n, err)
	}

	got, err = a.RecordForgottenHomeKeys(ctx, homePlace, keysOwner, []HomeKey{running, forgotten})
	want("RecordForgottenHomeKeys", got, err)

	owed, err := a.OwedClosedComputeHomes(ctx)
	if err != nil || len(owed) != 1 || owed[0].Compute != forgottenCompute || owed[0].Entity != "e-forgotten" ||
		owed[0].Org != keysOwner.Org || owed[0].User != keysOwner.User || owed[0].Workspace != "" {
		t.Fatalf("owed = %+v, %v, want the forgotten key alone, its owner's", owed, err)
	}

	// ASKED AGAIN WHILE OWED, it is the same debt.
	if got, err := a.RecordForgottenHomeKeys(ctx, homePlace, keysOwner, []HomeKey{forgotten}); err != nil ||
		len(got.Forgotten)+len(got.Uncertain) != 0 {
		t.Fatalf("a key already owed was judged %+v, %v", got, err)
	}

	if err := a.MarkComputeHomeRevoked(ctx, forgottenCompute, homePlace); err != nil {
		t.Fatalf("MarkComputeHomeRevoked: %v", err)
	}

	// LISTED AGAIN AFTER THAT, it is owed again.
	if got, err := a.RecordForgottenHomeKeys(ctx, homePlace, keysOwner, []HomeKey{forgotten}); err != nil ||
		len(got.Forgotten) != 1 {
		t.Fatalf("a revoked key listed again was judged %+v, %v", got, err)
	}

	if owed, err := a.OwedClosedComputeHomes(ctx); err != nil || len(owed) != 1 || owed[0].RevokedAt != "" {
		t.Fatalf("after it was listed again, owed = %+v, %v", owed, err)
	}

	// ONCE THE CHARGED COMPUTE IS PROVED GONE, its unrecorded key is forgotten too, and names its workspace.
	charged, err = a.WorkspaceCompute(ctx, charged.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.MarkComputeGone(ctx, charged.ID, charged.Epoch, workspace.ProofInventoryAbsent, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if got, err := a.RecordForgottenHomeKeys(ctx, homePlace, keysOwner, []HomeKey{running}); err != nil ||
		len(got.Forgotten) != 1 {
		t.Fatalf("a gone compute's unrecorded key was judged %+v, %v", got, err)
	}

	homes, err := a.ComputeHomes(ctx, charged.ID)
	if err != nil || len(homes) != 1 || homes[0].Workspace != charged.WorkspaceID {
		t.Fatalf("ComputeHomes = %+v, %v, want one naming %s", homes, err, charged.WorkspaceID)
	}
}

// A ROW THAT NAMES ANOTHER KEY FOR THE COMPUTE SETTLES NOTHING OF THIS ONE, and a compute the ledger does
// not hold is no proof for a row that names its workspace.
func TestAnUnaccountedHomeKeyIsNotTakenForAnother(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	_, c := runningWorkspace(t, a, g, "named")
	ctx := t.Context()

	if err := a.RecordComputeHome(ctx, c.ID, homePlace, homeEntity, keysOwner.Org, keysOwner.User); err != nil {
		t.Fatal(err)
	}

	got, err := a.RecordForgottenHomeKeys(ctx, homePlace, keysOwner, []HomeKey{{c.ID, homeEntity}, {c.ID, "another"}})
	if err != nil || len(got.Forgotten) != 0 || len(got.Uncertain) != 1 || got.Uncertain[0].Entity != "another" {
		t.Fatalf("judged %+v, %v, want the other name uncertain and the recorded one left", got, err)
	}

	// NOR ONCE THE COMPUTE IS GONE: its one row at the place is the recorded name's, so the other cannot be owed.
	c, err = a.WorkspaceCompute(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.MarkComputeGone(ctx, c.ID, c.Epoch, workspace.ProofInventoryAbsent, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	got, err = a.RecordForgottenHomeKeys(ctx, homePlace, keysOwner, []HomeKey{{c.ID, "another"}})
	if err != nil || len(got.Forgotten) != 0 || len(got.Uncertain) != 1 {
		t.Fatalf("once its compute was gone, judged %+v, %v, want the other name uncertain", got, err)
	}

	if err := a.MarkComputeHomeRevoked(ctx, forgottenCompute, homePlace); !errors.Is(err, ErrComputeNotFound) {
		t.Fatalf("a compute with no row was marked revoked: %v", err)
	}

	// A ROW THAT NAMES A WORKSPACE WAS A START'S, whose compute the ledger no longer holds: not listed, not marked.
	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO workspace_compute_homes (compute_id, place, workspace_id, backend,
			owner_org, owner_user, entity, state, recorded_at) VALUES ($1, $2, 'ws', 'cephfs', 1, 2, 'e', 'owed', 't')`,
			forgottenCompute, homePlace)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if owed, err := a.OwedClosedComputeHomes(ctx); err != nil || len(owed) != 1 || owed[0].Compute != c.ID {
		t.Fatalf("owed = %+v, %v, want the gone compute's alone", owed, err)
	}

	if err := a.MarkComputeHomeRevoked(ctx, forgottenCompute, homePlace); !errors.Is(err, ErrComputeNotFound) {
		t.Fatalf("a start's key whose compute is not held was marked revoked: %v", err)
	}

	if _, err := a.RecordForgottenHomeKeys(ctx, homePlace, HomeOwner{}, nil); !errors.Is(err, ErrComputeHomeRefused) {
		t.Fatalf("a forgotten key of no owner answered %v", err)
	}
}

// THE OWNERS THAT PROVE A HOME OURS are those of workspaces, of keys and of removals, each once.
func TestTheHomesOwnersAreEveryOneTheLedgerHolds(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	runningWorkspace(t, a, g, "owned")
	ctx := t.Context()

	if _, err := a.RecordForgottenHomeKeys(ctx, homePlace, HomeOwner{Org: 7, User: 8},
		[]HomeKey{{forgottenCompute, "e"}}); err != nil {
		t.Fatal(err)
	}

	if _, err := a.BeginHomeRemoval(ctx, 41, 42, "cephfs", testPlace, "", "operator"); err != nil {
		t.Fatal(err)
	}

	got, err := a.HomeOwners(ctx)
	if want := []HomeOwner{{7, 8}, {41, 42}, keysOwner}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("HomeOwners = %v, %v, want %v", got, err, want)
	}
}
