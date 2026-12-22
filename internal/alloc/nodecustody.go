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

// ProvedHolding is a lease's proved holder and the custody hash it registered with, as the ledger keeps
// them (#2345); empty for none.
type ProvedHolding struct {
	Holder      string
	CustodyHash string
}

// RecordProvedHolder records the process a proved custody claim moved an open lease to, now, and
// the custody hash it registered with (#2340, #2345): what an operator is told a fenced lease by,
// what a restarted plane restores the claimant's fence from, and what a later process of its host
// proves it gone by. An empty hash records a claimant whose registration is not kept. It writes only
// over read, the record its caller read, and answers whether it wrote: a move made since is never undone.
func (a *Allocator) RecordProvedHolder(ctx context.Context, leaseID string, read, now ProvedHolding) (bool, error) {
	var wrote bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		n, err := state.WriteQueries(tx).RecordLeaseProvedHolder(ctx, ledgerdb.RecordLeaseProvedHolderParams{
			ProvedHolder: now.Holder, ProvedAt: ts(a.now().UTC()), ProvedCustodyHash: now.CustodyHash, ID: leaseID,
			ReadHolder: read.Holder, ReadCustodyHash: read.CustodyHash,
		})
		if err != nil {
			return fmt.Errorf("alloc: record lease %s's proved holder: %w", leaseID, err)
		}

		wrote = n > 0

		return nil
	})

	return wrote, err
}

// RecordCustodyHash keeps a node process's custody hash as its registration said it (#2345), the first
// said for it, and forgets the node's others but its newest 64 and its open leases' proved holders'.
func (a *Allocator) RecordCustodyHash(ctx context.Context, node, incarnation, custodyHash string) error {
	if custodyHash == "" {
		return nil
	}

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		if err := q.RecordNodeCustodyHash(ctx, ledgerdb.RecordNodeCustodyHashParams{
			Node: node, Incarnation: incarnation, CustodyHash: custodyHash, RegisteredAt: ts(a.now().UTC()),
		}); err != nil {
			return err
		}

		return q.PruneNodeCustodyHashes(ctx, node)
	})
	if err != nil {
		return fmt.Errorf("alloc: keep node %s's process %s's custody hash: %w", node, incarnation, err)
	}

	return nil
}

// CustodyHashOf is the custody hash a node process registered with, as kept (#2345); empty where none is.
func (a *Allocator) CustodyHashOf(ctx context.Context, node, incarnation string) (string, error) {
	var hash string

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ReadProcessCustodyHash(ctx, ledgerdb.ReadProcessCustodyHashParams{
			Node: node, Incarnation: incarnation,
		})
		if err != nil {
			return err
		}

		if len(rows) > 0 {
			hash = rows[0]
		}

		return nil
	})
	if err != nil {
		return "", fmt.Errorf("alloc: read node %s's process %s's custody hash: %w", node, incarnation, err)
	}

	return hash, nil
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
		rows, err := state.ReadQueries(q).ListProvedLeases(ctx, node)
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

// FinishedLease is an open lease whose job's result GitHub has already reported.
type FinishedLease struct {
	ID, Tier, Node, Result string
	Phase                  Phase
	// ResultAt is when billet recorded the result.
	ResultAt string
	// KeptUntil is when a hold on its VM ended, or empty where none was opened.
	KeptUntil string
	// Owed says the control plane still keeps the job's completion and asks its node to end it.
	Owed bool
}

// FinishedStillHeld lists the open leases whose job's result is recorded, oldest result first, without
// those a hold keeps on purpose. One just finished is here until its destroy lands, so a caller judges by
// how long ago the result was.
func (a *Allocator) FinishedStillHeld(ctx context.Context) ([]FinishedLease, error) {
	var out []FinishedLease

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListFinishedStillHeld(ctx, ts(a.now().UTC()))
		if err != nil {
			return err
		}

		out = make([]FinishedLease, 0, len(rows))
		for _, r := range rows {
			out = append(out, FinishedLease{ID: r.ID, Tier: r.Tier, Node: r.Node, Phase: Phase(r.Phase),
				Result: r.Result, ResultAt: r.ResultAt, KeptUntil: r.KeptUntil, Owed: r.Owed > 0})
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("alloc: list finished jobs still held: %w", err)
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
