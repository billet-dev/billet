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
	// ProvedHolder is the process a proved custody claim moved the lease to and ProvedCustodyHash
	// the hash it registered with (#2345), empty for a lease no proved claim moved.
	ProvedHolder      string
	ProvedCustodyHash string
}

// RecordProvedHolder records the process a proved custody claim moved an open lease to, now, and
// the custody hash it registered with (#2340, #2345): what an operator is told a fenced lease by,
// what a restarted plane restores the claimant's fence from, and what a later process of its host
// proves it gone by. An empty hash records a claimant whose hash the plane does not know.
func (a *Allocator) RecordProvedHolder(ctx context.Context, leaseID, holder, custodyHash string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := state.WriteQueries(tx).RecordLeaseProvedHolder(ctx, ledgerdb.RecordLeaseProvedHolderParams{
			ProvedHolder: holder, ProvedAt: ts(a.now().UTC()), ProvedCustodyHash: custodyHash, ID: leaseID,
		}); err != nil {
			return fmt.Errorf("alloc: record lease %s's proved holder: %w", leaseID, err)
		}

		return nil
	})
}

// ProvedLease is an open lease a proved custody claim moved, as the ledger keeps it (#2345).
type ProvedLease struct {
	ID          string
	RequestID   int64
	Holder      string
	CustodyHash string
}

// ProvedLeases lists a node's open leases a proved custody claim moved, quarantined ones included:
// what its registration restores their claimants' fences from.
func (a *Allocator) ProvedLeases(ctx context.Context, node string) ([]ProvedLease, error) {
	var out []ProvedLease

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListProvedLeases(ctx, sql.NullString{String: node, Valid: true})
		if err != nil {
			return err
		}

		for _, r := range rows {
			out = append(out, ProvedLease{ID: r.ID, RequestID: r.RequestID.Int64, Holder: r.ProvedHolder,
				CustodyHash: r.ProvedCustodyHash})
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("alloc: read node %s's leases a proved claim moved: %w", node, err)
	}

	return out, nil
}

// FencedLease is an open lease a proved custody claim moved that nobody renewed by its expiry
// (#2340): charged, its compute unconfirmed, waiting for an operator.
type FencedLease struct {
	ID, Tier, Node, Phase string
	// Holder is the process the claim moved it to, and ProvedAt when.
	Holder, ProvedAt string
	// LastRenewed is when anything last renewed it.
	LastRenewed string
}

// FencedUnrenewed lists the open leases a proved custody claim moved that nobody renewed by their
// expiry, on this allocator's clock.
func (a *Allocator) FencedUnrenewed(ctx context.Context) ([]FencedLease, error) {
	var out []FencedLease

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListFencedUnrenewed(ctx, ts(a.now().UTC()))
		if err != nil {
			return err
		}

		out = make([]FencedLease, 0, len(rows))
		for _, r := range rows {
			out = append(out, FencedLease{ID: r.ID, Tier: r.Tier, Node: r.Node, Phase: r.Phase,
				Holder: r.ProvedHolder, ProvedAt: r.ProvedAt, LastRenewed: r.HeartbeatAt})
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("alloc: list leases fenced to a claimant and unrenewed: %w", err)
	}

	return out, nil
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
			Current: row.CurrentIncarnation, ProvedHolder: row.ProvedHolder, ProvedCustodyHash: row.ProvedCustodyHash}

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
