package app

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
)

// A KEY'S MINT AND ROTATION CARRY THEIR FENCE TO THE LEDGER'S WRITE (#1530): held to a
// claim the ledger does not hold, each is refused there with ErrNotTheController and
// names no key; held to none, each goes on as before.
func TestAKeysMintAndRotationCarryTheirFenceToTheWrite(t *testing.T) {
	t.Parallel()
	a, cfg := sealingLedger(t)
	const deployment = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	if _, _, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, deployment, "operator",
		alloc.AtControllerEpoch(7)); !errors.Is(err, alloc.ErrNotTheController) {
		t.Fatalf("a mint held to a claim the ledger does not hold answered %v", err)
	}
	if keys, err := a.SealingKeys(t.Context()); err != nil || len(keys) != 0 {
		t.Fatalf("a refused mint named %+v, %v", keys, err)
	}

	first, minted, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, deployment, "operator")
	if err != nil || !minted {
		t.Fatalf("a mint held to no claim: %v", err)
	}

	ring := SealingRing(t.Context(), cfg, deployment, a)
	if _, _, _, err := RotateSealingKey(t.Context(), a, ring, cfg.Server.IdentityDir, "operator",
		alloc.AtControllerEpoch(7)); !errors.Is(err, alloc.ErrNotTheController) {
		t.Fatalf("a rotation held to a claim the ledger does not hold answered %v", err)
	}
	if current, err := a.CurrentSealingKey(t.Context()); err != nil || current != first {
		t.Fatalf("a refused rotation left %q current, %v; want %s", current, err, first)
	}
}
