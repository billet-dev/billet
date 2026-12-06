package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

// A KEY WRITE HELD TO A CLAIM IS REFUSED UNLESS THE LEDGER HOLDS THAT CLAIM NOW (#1530),
// read in the write's own transaction: no claim at all, a claim at another epoch, and an
// epoch of zero each refuse with ErrNotTheController and record nothing; the claim's own
// epoch registers and rotates. A write held to no claim is as it was.
func TestAKeyWriteHeldToAClaimIsRefusedUnlessTheLedgerHoldsIt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, admin := openTestLedgerPair(t, true)
	a, err := New(admin, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil)
	if err != nil {
		t.Fatal(err)
	}
	identity := t.TempDir()
	first, firstFP := installKey(t, identity)

	for name, c := range map[string]struct {
		epoch int64
		says  string
	}{
		"held to no claim": {0, "it is held to no claim"},
		"before any claim": {1, "the ledger records no controller claim"},
	} {
		err := a.RegisterSealingKey(ctx, first, firstFP, "operator test", AtControllerEpoch(c.epoch))
		if !errors.Is(err, ErrNotTheController) || !strings.Contains(err.Error(), c.says) {
			t.Fatalf("%s: answered %v, want ErrNotTheController saying %q", name, err, c.says)
		}
	}

	if _, err := db.ClaimController(ctx, "host-a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	ledgertest.StageSuccessor(t, admin, "host-b")
	holder, epoch, err := a.ControllerClaim(ctx)
	if err != nil || holder != "host-b" || epoch != 2 {
		t.Fatalf("the claim reads %q at %d, %v; want host-b at 2", holder, epoch, err)
	}

	// HELD TO NO CLAIM WHERE ONE EXISTS: epoch zero is none, whatever the ledger holds.
	if err := a.RegisterSealingKey(ctx, first, firstFP, "operator test", AtControllerEpoch(0)); !errors.Is(err,
		ErrNotTheController) {
		t.Fatalf("a registration held to epoch zero answered %v", err)
	}

	err = a.RegisterSealingKey(ctx, first, firstFP, "operator test", AtControllerEpoch(1))
	if !errors.Is(err, ErrNotTheController) || !strings.Contains(err.Error(), "host-b holds it at epoch 2") {
		t.Fatalf("a registration held to a claim moved on answered %v", err)
	}
	if keys, err := a.SealingKeys(ctx); err != nil || len(keys) != 0 {
		t.Fatalf("a refused registration recorded %+v, %v", keys, err)
	}
	if err := a.RegisterSealingKey(ctx, first, firstFP, "operator test", AtControllerEpoch(2)); err != nil {
		t.Fatalf("a registration held to the claim the ledger holds: %v", err)
	}

	second, secondFP := installKey(t, identity)
	if _, err := a.RotateSealingKey(ctx, first, second, secondFP, "operator test", nil, map[string]string{},
		AtControllerEpoch(1)); !errors.Is(err, ErrNotTheController) {
		t.Fatalf("a rotation held to a claim moved on answered %v", err)
	}
	if current, err := a.CurrentSealingKey(ctx); err != nil || current != first {
		t.Fatalf("a refused rotation left %q current, %v; want %s", current, err, first)
	}
	if _, err := a.RotateSealingKey(ctx, first, second, secondFP, "operator test", nil, map[string]string{},
		AtControllerEpoch(2)); err != nil {
		t.Fatalf("a rotation held to the claim the ledger holds: %v", err)
	}

	// HELD TO NO CLAIM, AS BEFORE: a write that asks for no fence is not refused for one.
	third, thirdFP := installKey(t, identity)
	if _, err := a.RotateSealingKey(ctx, second, third, thirdFP, "operator test", nil, map[string]string{}); err != nil {
		t.Fatalf("a rotation held to no claim: %v", err)
	}
}
