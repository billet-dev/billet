package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// LeaseLaunch is what the ledger keeps of a lease's launch (#2340): the process it was first bound
// to and the custody hash that process registered with, both written once, beside the node's
// current process.
type LeaseLaunch struct {
	Incarnation string
	CustodyHash string
	Current     string
}

// QuarantineLapsed reports whether a lease is quarantined and nobody renewed it by its expiry, on
// this allocator's clock, as the reaper judges a holder that stopped heartbeating (#2340).
func (a *Allocator) QuarantineLapsed(ctx context.Context, leaseID string) (bool, error) {
	var n int64

	err := a.db.View(ctx, func(q querier) error {
		var err error
		n, err = state.ReadQueries(q).LeaseQuarantineLapsed(ctx, ledgerdb.LeaseQuarantineLapsedParams{
			ID: leaseID, Cutoff: ts(a.now().UTC()),
		})

		return err
	})
	if err != nil {
		return false, fmt.Errorf("alloc: read whether lease %s lapsed in quarantine: %w", leaseID, err)
	}

	return n > 0, nil
}

// LeaseLaunch reads a lease's launch facts and its node's current process in one read. A lease the
// ledger does not hold is ErrLeaseNotFound, and a read that fails is an error, never none.
func (a *Allocator) LeaseLaunch(ctx context.Context, leaseID string) (LeaseLaunch, error) {
	var out LeaseLaunch

	err := a.db.View(ctx, func(q querier) error {
		row, err := state.ReadQueries(q).ReadLeaseLaunch(ctx, leaseID)
		if err != nil {
			return err
		}

		out = LeaseLaunch{Incarnation: row.LaunchIncarnation, CustodyHash: row.LaunchCustodyHash,
			Current: row.CurrentIncarnation}

		return nil
	})

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return LeaseLaunch{}, fmt.Errorf("%w: %s", ErrLeaseNotFound, leaseID)
	case err != nil:
		return LeaseLaunch{}, fmt.Errorf("alloc: read lease %s's launch: %w", leaseID, err)
	}

	return out, nil
}
