package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/workspace"
)

// A KEY SETTLED BY HAND NAMES WHO SETTLED IT (#1280), only once its compute is proved gone; a second record, by hand
// or the controller's, changes nothing, and a key the cluster lists again is owed as if nobody had settled it.
func TestAHomeKeySettledByHandNamesItsOperator(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	_, c := runningWorkspace(t, a, g, "homed")
	ctx := t.Context()

	if err := a.RecordComputeHome(ctx, c.ID, homePlace, homeEntity, 9919, 583231); err != nil {
		t.Fatalf("RecordComputeHome: %v", err)
	}

	owed, err := a.AllOwedComputeHomes(ctx)
	if err != nil || len(owed) != 1 || owed[0].Phase != workspace.PhaseRunning || owed[0].Entity != homeEntity ||
		owed[0].Place != homePlace || owed[0].Org != 9919 || owed[0].User != 583231 || owed[0].RecordedAt == "" {
		t.Fatalf("AllOwedComputeHomes = %+v, %v, want the running compute's key", owed, err)
	}

	if _, err := a.SettleComputeHome(ctx, c.ID, homePlace, "operator ana"); !errors.Is(err, ErrNoProof) {
		t.Fatalf("a running compute's key settled: %v, want ErrNoProof", err)
	}

	c, err = a.WorkspaceCompute(ctx, c.ID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	if err := a.MarkComputeGone(ctx, c.ID, c.Epoch, workspace.ProofInventoryAbsent, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	for _, by := range []string{" ", strings.Repeat("a", MaxHomeRemovalAsker+1)} {
		if _, err := a.SettleComputeHome(ctx, c.ID, homePlace, by); err == nil ||
			!strings.Contains(err.Error(), "names who settled it") {
			t.Errorf("a key settled by a name of %d bytes: %v", len(by), err)
		}
	}

	if was, err := a.SettleComputeHome(ctx, c.ID, homePlace, "operator ana"); err != nil || !was {
		t.Fatalf("SettleComputeHome = %t, %v, want the key settled", was, err)
	}

	if was, err := a.SettleComputeHome(ctx, c.ID, homePlace, "operator bo"); err != nil || was {
		t.Fatalf("a second settlement = %t, %v, want nothing changed", was, err)
	}

	if err := a.MarkComputeHomeRevoked(ctx, c.ID, homePlace); err != nil {
		t.Fatalf("MarkComputeHomeRevoked: %v", err)
	}

	settled, err := a.SettledComputeHomes(ctx, 10)
	if err != nil || len(settled) != 1 || settled[0].RevokedBy != "operator ana" || settled[0].RevokedAt == "" ||
		!settled[0].Revoked {
		t.Fatalf("SettledComputeHomes = %+v, %v, want ana's alone", settled, err)
	}

	if owed, err := a.AllOwedComputeHomes(ctx); err != nil || len(owed) != 0 {
		t.Fatalf("a settled key is still owed: %+v, %v", owed, err)
	}

	// LISTED BY THE CLUSTER AGAIN, it is owed by nobody's hand, and the control plane's own revocation names none.
	if _, err := a.RecordForgottenHomeKeys(ctx, homePlace, keysOwner, []HomeKey{{c.ID, homeEntity}}); err != nil {
		t.Fatalf("RecordForgottenHomeKeys: %v", err)
	}

	homes, err := a.ComputeHomes(ctx, c.ID)
	if err != nil || len(homes) != 1 || homes[0].Revoked || homes[0].RevokedBy != "" {
		t.Fatalf("a key owed again = %+v, %v, want it owed and settled by nobody", homes, err)
	}

	if err := a.MarkComputeHomeRevoked(ctx, c.ID, homePlace); err != nil {
		t.Fatalf("MarkComputeHomeRevoked: %v", err)
	}

	if settled, err := a.SettledComputeHomes(ctx, 10); err != nil || len(settled) != 0 {
		t.Fatalf("the control plane's own revocation is listed as an operator's: %+v, %v", settled, err)
	}

	// A KEY OF A COMPUTE THE LEDGER DOES NOT HOLD is listed with no phase.
	if _, err := a.RecordForgottenHomeKeys(ctx, homePlace, keysOwner, []HomeKey{{strings.Repeat("e", 32), "e"}}); err != nil {
		t.Fatalf("RecordForgottenHomeKeys: %v", err)
	}

	if owed, err := a.AllOwedComputeHomes(ctx); err != nil || len(owed) != 1 || owed[0].Phase != "" {
		t.Fatalf("a forgotten key's compute = %+v, %v, want no phase", owed, err)
	}
}
