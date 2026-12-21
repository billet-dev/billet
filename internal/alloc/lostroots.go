package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
	"github.com/billet-dev/billet/internal/workspace"
)

// LostRoot is the root disk of a compute an operator asserted gone (workspace.ProofOperatorForced), which its own
// host never discarded and no other has proved gone from its store (#2336).
type LostRoot struct {
	Compute   string
	Kind      workspace.Kind
	Workspace string
	Golden    string
	// Node is the host it was lost with, and Store the one it is in.
	Node, Store string
	GoneAt      string
	// AskedAt is when a host was last asked to discard it, empty for never, AskedNode that host, empty where none
	// could be asked, and Detail what stood in the way.
	AskedAt, AskedNode, Detail string
	// Held is a disk that may carry something still wanted, which is never discarded.
	Held bool
	// Recovering is a held disk whose workspace's recovery is asked for at WorkspaceEpoch with every VMM of it
	// proved gone: discarded only once its caller found nothing that would refuse the recovery.
	Recovering     bool
	WorkspaceEpoch int64
}

// LeavesARoot says whether c, asserted gone by an operator, left a root disk in a store for another host to discard: a
// Firecracker compute's is an image of the store its hosts share, and no other backend's is.
func LeavesARoot(c workspace.Compute) bool {
	return c.Phase == workspace.PhaseGone && c.GoneProof == workspace.ProofOperatorForced && c.StoreID != "" &&
		c.Provider == config.ProviderFirecracker
}

// LostRoots lists every root disk owed a discard, the one asked longest ago first, held ones among them.
func (a *Allocator) LostRoots(ctx context.Context) ([]LostRoot, error) {
	var out []LostRoot

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListLostRoots(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the root disks lost hosts left: %w", err)
		}

		for i := range rows {
			r := &rows[i]
			out = append(out, LostRoot{Compute: r.ID, Kind: workspace.Kind(r.Kind), Workspace: r.WorkspaceID,
				Golden: r.GoldenID, Node: r.Node, Store: r.StoreID, GoneAt: r.GoneAt, AskedAt: r.AskedAt, AskedNode: r.AskedNode,
				Detail: r.Detail, Held: r.Held != 0, Recovering: r.Recovering != 0, WorkspaceEpoch: r.WorkspaceEpoch})
		}

		return nil
	})

	return out, err
}

// LostRootGenerations is the suspensions compute's root may carry a snapshot of, which its discard names.
func (a *Allocator) LostRootGenerations(ctx context.Context, compute string) ([]string, error) {
	var out []string

	err := a.db.View(ctx, func(tx querier) error {
		var err error

		if out, err = state.ReadQueries(tx).ListLostRootGenerations(ctx, compute); err != nil {
			return fmt.Errorf("alloc: list the suspensions %s's root may carry: %w", compute, err)
		}

		return nil
	})

	return out, err
}

// NoteLostRoot records that node was asked to discard compute's root and did not prove it gone, and why; node is
// empty where no host could be asked. One already proved gone keeps its proof.
func (a *Allocator) NoteLostRoot(ctx context.Context, compute, node, detail string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).NoteLostRootAsked(ctx, ledgerdb.NoteLostRootAskedParams{
			ComputeID: compute, AskedAt: ts(a.now()), Node: node, Detail: boundDetail(detail),
		}); err != nil {
			return fmt.Errorf("alloc: record what holds %s's root: %w", compute, err)
		}

		return nil
	})
}

// FinishLostRoot records that node proved compute's root gone from its store, once: a second proof changes
// nothing, and a compute not released on an operator's assertion is refused.
func (a *Allocator) FinishLostRoot(ctx context.Context, compute, node string) error {
	if compute == "" || node == "" {
		return errors.New("alloc: a root's discard names its compute and the host that proved it")
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		c, err := readComputeTx(ctx, q, compute)
		if err != nil {
			return err
		}

		if !LeavesARoot(c) {
			return fmt.Errorf("%w: compute %s left no root disk another host discards", ErrWorkspaceRefused, compute)
		}

		if _, err := q.FinishLostRoot(ctx, ledgerdb.FinishLostRootParams{
			ComputeID: compute, At: ts(a.now()), Node: node,
		}); err != nil {
			return fmt.Errorf("alloc: record %s's root discarded: %w", compute, err)
		}

		return nil
	})
}
