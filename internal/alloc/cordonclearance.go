package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// CordonProofSpan is how long a cordoned host must say it runs nothing, without a break,
// before it is drained: the absence grace every proof of absence spans.
const CordonProofSpan = computeAbsenceGrace

// CordonClearanceTarget is a cordoned host the control plane asks what it runs (#1673),
// and the cordon it was listed under.
type CordonClearanceTarget struct {
	Node       string
	CordonedAt string
}

// CordonClearanceTargets lists the cordoned hosts in contact that nothing in the ledger
// holds: no lease and no workspace compute.
func (a *Allocator) CordonClearanceTargets(ctx context.Context) ([]CordonClearanceTarget, error) {
	var out []CordonClearanceTarget

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListCordonClearanceTargets(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the cordoned hosts to ask what they run: %w", err)
		}

		out = make([]CordonClearanceTarget, 0, len(rows))
		for _, r := range rows {
			out = append(out, CordonClearanceTarget{Node: r.Name, CordonedAt: r.CordonedAt})
		}

		return nil
	})

	return out, err
}

// CordonClearanceObservation is one cordoned host's fenced answer to what it runs.
type CordonClearanceObservation struct {
	Node string
	// CordonedAt is the cordon the host was listed under; an answer is recorded only
	// under the cordon it was asked under.
	CordonedAt string
	// Fence is what the caller read BEFORE it asked.
	Fence NodeFence
	// Empty says the host read its provider and found no billet compute. An answer that
	// is not empty, or that is not an answer, is not.
	Empty bool
	// Running says the host read its provider and listed compute.
	Running bool
	// AskedAt is when the question was put, read before it was dispatched; zero is no
	// answer. A run is measured from when its first answer was recorded to when its
	// latest was asked, as a pool host's clearance is, so neither a first answer delayed
	// in the host's queue nor a later one delayed in the ledger can span the grace.
	AskedAt time.Time
}

// RecordCordonClearance stores one answer to a cordoned host's clearance, or ends its
// run (#1673).
//
// THE WHOLE CONTENT IS ITS REFUSALS, in one transaction with the write, as a pool host's
// clearance: the host must still be cordoned under the cordon it was asked under, which
// keeps it out of placement; nothing in the ledger may hold it; and its epoch and
// launch-dispatch generation must be the ones read before it was asked, so a launch
// dispatched since, or a registration since, refuses the answer. Any refusal of a
// non-empty or failed answer ends the run, and an empty one extends it.
func (a *Allocator) RecordCordonClearance(ctx context.Context, obs CordonClearanceObservation) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		row, err := q.ReadNodeCordon(ctx, obs.Node)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("alloc: read node %s's cordon: %w", obs.Node, err)
		case row.CordonedAt == "" || row.CordonedAt != obs.CordonedAt:
			return nil
		}

		end := func() error {
			if err := q.EndCordonClearanceRun(ctx, obs.Node); err != nil {
				return fmt.Errorf("alloc: end node %s's clearance run: %w", obs.Node, err)
			}

			return nil
		}

		counts, err := q.CountNodeHoldings(ctx, obs.Node)
		if err != nil {
			return fmt.Errorf("alloc: count what %s holds: %w", obs.Node, err)
		}

		if counts.Outstanding > 0 || !obs.Empty || obs.AskedAt.IsZero() ||
			row.Epoch != obs.Fence.Epoch || row.DispatchGeneration != obs.Fence.Dispatch {
			return end()
		}

		if _, err := q.RecordCordonClearanceRun(ctx, ledgerdb.RecordCordonClearanceRunParams{
			Epoch: row.Epoch, Dispatch: row.DispatchGeneration, Recorded: ts(a.now().UTC()),
			Asked: ts(obs.AskedAt.UTC()), Name: obs.Node, CordonedAt: obs.CordonedAt,
		}); err != nil {
			return fmt.Errorf("alloc: record node %s's clearance: %w", obs.Node, err)
		}

		return nil
	})
}

// cordonClearanceProved reports whether a cordoned host's clearance run proves it runs
// nothing: two empty answers spanning the absence grace, the run taken under the host's
// current epoch and launch-dispatch generation. The span is between the two answers and
// never to the current time, as a pool host's clearance (poolClearanceProved).
func cordonClearanceProved(row *ledgerdb.ReadNodeCordonRow) bool {
	if row.CordonedAt == "" || row.CordonClearSince == "" || row.CordonClearObservedAt == "" ||
		row.CordonClearEpoch != row.Epoch || row.CordonClearDispatch != row.DispatchGeneration {
		return false
	}

	since, err := time.Parse(timestampFormat, row.CordonClearSince)
	if err != nil {
		return false
	}

	observed, err := time.Parse(timestampFormat, row.CordonClearObservedAt)
	if err != nil {
		return false
	}

	return !observed.Before(since.Add(computeAbsenceGrace))
}
