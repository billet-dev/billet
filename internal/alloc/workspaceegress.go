package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
	"github.com/billet-dev/billet/internal/workspace"
)

// ErrWorkspaceEgressReport refuses a report of a workspace's egress that is not one (#1484).
var ErrWorkspaceEgressReport = errors.New("alloc: a workspace egress report")

// MaxWorkspaceEgressReport bounds how many computes one report names, closed and served together.
const MaxWorkspaceEgressReport = 4096

// WorkspaceEgressReport is what a node says of its workspaces' egress (#1484): each compute it closed,
// with why, and each it serves, by compute id. A compute in neither is one it says nothing of, and
// what was said of it stays.
type WorkspaceEgressReport struct {
	Closed map[string]workspace.EgressClosedWhy
	Served []string
}

// Validate refuses a report naming a compute that is not one, a reason outside the closed set, a
// compute both closed and served, or more than the bound.
func (r WorkspaceEgressReport) Validate() error {
	if len(r.Closed)+len(r.Served) > MaxWorkspaceEgressReport {
		return fmt.Errorf("%w names more than %d computes", ErrWorkspaceEgressReport, MaxWorkspaceEgressReport)
	}

	for id, why := range r.Closed {
		if err := workspace.CheckID(id); err != nil {
			return fmt.Errorf("%w: a closed compute: %w", ErrWorkspaceEgressReport, err)
		}

		if !why.Valid() {
			return fmt.Errorf("%w: compute %s is closed for %q, which is no reason billet knows",
				ErrWorkspaceEgressReport, id, why)
		}
	}

	for _, id := range r.Served {
		if err := workspace.CheckID(id); err != nil {
			return fmt.Errorf("%w: a served compute: %w", ErrWorkspaceEgressReport, err)
		}

		if _, closed := r.Closed[id]; closed {
			return fmt.Errorf("%w says compute %s both closed and served", ErrWorkspaceEgressReport, id)
		}
	}

	return nil
}

// RecordWorkspaceEgress records what node says of its workspaces' egress (#1484): a closure on the
// workspace whose current compute it is said of, and a served compute's closure forgotten, each only
// for a compute the ledger charges node. An observation, which moves no epoch and decides nothing.
func (a *Allocator) RecordWorkspaceEgress(ctx context.Context, node string, r WorkspaceEgressReport) error {
	if err := r.Validate(); err != nil {
		return err
	}

	if len(r.Closed) == 0 && len(r.Served) == 0 {
		return nil
	}

	now := ts(a.now())

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		for _, id := range slices.Sorted(maps.Keys(r.Closed)) {
			if _, err := q.SetWorkspaceEgressClosed(ctx, ledgerdb.SetWorkspaceEgressClosedParams{
				EgressClosed: string(r.Closed[id]), CurrentCompute: id, EgressClosedSince: now, Node: node,
			}); err != nil {
				return fmt.Errorf("alloc: record compute %s's egress closed: %w", id, err)
			}
		}

		for _, id := range r.Served {
			if _, err := q.ClearWorkspaceEgressClosed(ctx, ledgerdb.ClearWorkspaceEgressClosedParams{
				CurrentCompute: id, Node: node,
			}); err != nil {
				return fmt.Errorf("alloc: forget compute %s's egress closed: %w", id, err)
			}
		}

		return nil
	})
}
