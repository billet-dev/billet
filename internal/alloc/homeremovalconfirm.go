package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// HoldsControllerClaim is nil only where this ledger still holds the controller's claim at epoch, asked in a write
// transaction, so a controller replaced a moment ago answers that it was (#2295).
func (a *Allocator) HoldsControllerClaim(ctx context.Context, epoch int64) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return sealingWrite{epoch: epoch, fenced: true}.checkClaimTx(ctx, tx)
	})
}

// ConfirmHomeRemovalRun is nil only where this ledger, at the controller's claim of epoch, holds CephFS removal want
// exactly as the run about to ask the cluster read it: open, at its delete, held by that run under a window not yet
// passed (#2295). A removal run against a copy of the ledger is recorded in the copy alone, so the controller's own
// holds none of it and refuses. Only the words of its detail are not compared.
func (a *Allocator) ConfirmHomeRemovalRun(ctx context.Context, epoch int64, want HomeRemoval) error {
	if want.ID == "" || want.Run == "" || want.Backend != config.HomesCephFS {
		return fmt.Errorf("%w: a CephFS removal is confirmed by its id and its run", ErrHomeRemovalRefused)
	}

	if err := refuseAbandonStep(want.ID, want.Run); err != nil {
		return err
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := (sealingWrite{epoch: epoch, fenced: true}).checkClaimTx(ctx, tx); err != nil {
			return err
		}

		row, err := state.ReadQueries(tx).ReadHomeRemoval(ctx, want.ID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: the controller's ledger records no removal %s, so it was admitted in another "+
				"ledger", ErrHomeRemovalRefused, want.ID)
		case err != nil:
			return fmt.Errorf("alloc: read home removal %s: %w", want.ID, err)
		}

		got := homeRemovalOf(&row)

		until, err := got.Window()
		if err != nil {
			return err
		}

		same := got
		same.Detail = want.Detail

		switch {
		case same != want:
			return fmt.Errorf("%w: the controller's ledger holds removal %s otherwise than the run read it",
				ErrHomeRemovalRefused, want.ID)
		case !got.Open || got.Phase != HomeRemovalDeleting:
			return fmt.Errorf("%w: removal %s is not open at its delete", ErrHomeRemovalRefused, want.ID)
		case !until.After(a.now().Round(0)):
			return fmt.Errorf("%w: removal %s's window passed", ErrHomeRemovalRefused, want.ID)
		}

		return nil
	})
}
