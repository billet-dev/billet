package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// ErrRemovalNotTheControllers is a CephFS removal the controller's own ledger does not hold as the run read it: the
// run's ledger is another one, a copy of the deployment's, or the removal moved since (#2295). It is an
// ErrHomeRemovalRefused.
var ErrRemovalNotTheControllers = fmt.Errorf("%w: the controller's ledger does not hold it as this run read it",
	ErrHomeRemovalRefused)

// HoldsControllerClaim is nil only where this ledger still holds the controller's claim at epoch, asked in a write
// transaction, so a controller replaced a moment ago answers that it was (#2295).
func (a *Allocator) HoldsControllerClaim(ctx context.Context, epoch int64) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return sealingWrite{epoch: epoch, fenced: true}.checkClaimTx(ctx, tx)
	})
}

// HoldsClaim is nil only where this handle may still write: a controller's, only at the claim it holds, which every
// write transaction reads again.
func (a *Allocator) HoldsClaim(ctx context.Context) error {
	return a.db.Tx(ctx, func(*sql.Tx) error { return nil })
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
			return fmt.Errorf("%w: it records no removal %s, so that was admitted in another ledger",
				ErrRemovalNotTheControllers, want.ID)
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
			return fmt.Errorf("%w: it holds removal %s otherwise", ErrRemovalNotTheControllers, want.ID)
		case !got.Open || got.Phase != HomeRemovalDeleting:
			return fmt.Errorf("%w: removal %s is not open at its delete", ErrHomeRemovalRefused, want.ID)
		case !until.After(a.now().Round(0)):
			return fmt.Errorf("%w: removal %s's window passed", ErrHomeRemovalRefused, want.ID)
		}

		return nil
	})
}
