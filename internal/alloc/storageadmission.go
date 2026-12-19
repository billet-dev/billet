package alloc

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// ErrStorageCap is a workspace refused for storage (#516, ADR-017): a create or a fork that would
// take what open workspaces' checkouts are charged past server.workspaces.max_storage or one
// owner's past max_storage_per_owner, or that either would be judged against while a charge it sums
// cannot be told, since unknown headroom is not headroom. It wraps nothing of an existing
// workspace's: no work is touched to refuse it.
var ErrStorageCap = errors.New("the storage workspaces' checkouts may be charged is used up, or cannot be told")

// StorageLimits are server.workspaces' bounds on what open workspaces' checkouts are charged
// together (Deployment) and one owner's (PerOwner), in bytes; zero is no bound.
type StorageLimits struct {
	Deployment, PerOwner int64
}

// WithStorageLimits bounds what open workspaces' checkouts are charged (#516); the zero value bounds
// nothing.
func WithStorageLimits(limits StorageLimits) Option {
	return func(a *Allocator) { a.storage = limits }
}

// unknownChargesNamed is how many workspaces of unknown charge a refusal names.
const unknownChargesNamed = 5

// admitStorageTx refuses a workspace whose checkout node would create, reserved at reserved bytes,
// where a storage limit is set and it would pass it, or where it, or anything the limit sums, is a
// charge that cannot be told. ownerID is its owner's GitHub id, owner its login; an owner with no id
// is held to the deployment's limit alone. In the transaction that records the workspace.
func (a *Allocator) admitStorageTx(ctx context.Context, q state.ReadOps, ownerID int64, owner, node string,
	reserved int64,
) error {
	if a.storage.Deployment <= 0 && a.storage.PerOwner <= 0 {
		return nil
	}

	// ITS OWN CHARGE FIRST: a node that did not say the size it creates a checkout at gives it one
	// that cannot be told.
	if reserved <= 0 {
		return fmt.Errorf("%w: %w: node %s did not say the size it creates a workspace's checkout at, so this "+
			"workspace's charge cannot be told, and server.workspaces bounds storage; upgrade the node",
			ErrWorkspaceRefused, ErrStorageCap, node)
	}

	if a.storage.Deployment > 0 {
		if err := admitAgainstTx(ctx, q, a.storage.Deployment, reserved, 0, "server.workspaces.max_storage",
			"every open workspace's checkout"); err != nil {
			return err
		}
	}

	if a.storage.PerOwner > 0 && ownerID > 0 {
		if err := admitAgainstTx(ctx, q, a.storage.PerOwner, reserved, ownerID,
			"server.workspaces.max_storage_per_owner", owner+"'s open workspaces' checkouts"); err != nil {
			return err
		}
	}

	return nil
}

// admitAgainstTx holds reserved bytes more to limit, against what open workspaces' checkouts are
// charged (one owner's where ownerID is set, everyone's where it is 0); key and what name the limit
// and what it sums in a refusal.
func admitAgainstTx(ctx context.Context, q state.ReadOps, limit, reserved, ownerID int64, key, what string) error {
	byOwner := int64(0)
	if ownerID > 0 {
		byOwner = 1
	}

	sum, err := q.SumWorkspaceCharges(ctx, ledgerdb.SumWorkspaceChargesParams{ByOwner: byOwner, OwnerID: ownerID})
	if err != nil {
		return fmt.Errorf("alloc: sum what %s are charged: %w", what, err)
	}

	if sum.Unknown > 0 {
		rows, err := q.ListWorkspacesOfUnknownCharge(ctx, ledgerdb.ListWorkspacesOfUnknownChargeParams{
			ByOwner: byOwner, OwnerID: ownerID, MaxRows: unknownChargesNamed,
		})
		if err != nil {
			return fmt.Errorf("alloc: name the workspaces of unknown charge: %w", err)
		}

		return fmt.Errorf("%w: %w: %d of %s are charged a size this ledger cannot tell (%s), so %s cannot be "+
			"held to; resume or start each so its checkout is read, or remove it", ErrWorkspaceRefused,
			ErrStorageCap, sum.Unknown, what, unknownNames(rows, sum.Unknown), key)
	}

	if sum.Charged > limit || reserved > limit-sum.Charged {
		return fmt.Errorf("%w: %w: %s are charged %s, and this workspace's %s more would pass %s (%s)",
			ErrWorkspaceRefused, ErrStorageCap, what, config.ByteSize(sum.Charged).Approx(),
			config.ByteSize(reserved).Approx(), key, config.ByteSize(limit).Approx())
	}

	return nil
}

// unknownNames names rows, each as id (name, owner, state), and says how many of total it left
// out.
func unknownNames(rows []ledgerdb.ListWorkspacesOfUnknownChargeRow, total int64) string {
	names := make([]string, 0, len(rows))

	for _, r := range rows {
		names = append(names, fmt.Sprintf("%s (%s, %s's, %s)", r.ID, r.Name, r.Owner, r.State))
	}

	if more := total - int64(len(rows)); more > 0 {
		names = append(names, fmt.Sprintf("and %d more", more))
	}

	return strings.Join(names, ", ")
}

// StorageCharges is what open workspaces' checkouts are charged together (#516): Charged is the
// bytes each is charged where its charge is known, Unknown how many are charged a size the ledger
// cannot tell, and Named the oldest of those, at most unknownChargesNamed.
type StorageCharges struct {
	Charged, Unknown int64
	Named            []UnknownCharge
	// UnsizedNodes are the live nodes that run workspaces and said no size they create a checkout at,
	// on which a storage limit refuses every workspace placed.
	UnsizedNodes []string
}

// UnknownCharge is a workspace charged a size the ledger cannot tell.
type UnknownCharge struct {
	ID, Name, Owner, State string
}

// StorageLimits are the storage limits this allocator admits against (#516).
func (a *Allocator) StorageLimits() StorageLimits { return a.storage }

// WorkspaceStorageCharges is what every open workspace's checkout is charged together, read as a
// create's admission reads it (#516).
func (a *Allocator) WorkspaceStorageCharges(ctx context.Context) (StorageCharges, error) {
	var out StorageCharges

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		sum, err := q.SumWorkspaceCharges(ctx, ledgerdb.SumWorkspaceChargesParams{})
		if err != nil {
			return fmt.Errorf("alloc: sum what open workspaces' checkouts are charged: %w", err)
		}

		out = StorageCharges{Charged: sum.Charged, Unknown: sum.Unknown}

		if out.UnsizedNodes, err = q.ListUnsizedWorkspaceNodes(ctx); err != nil {
			return fmt.Errorf("alloc: read which nodes said no checkout size: %w", err)
		}

		if sum.Unknown == 0 {
			return nil
		}

		rows, err := q.ListWorkspacesOfUnknownCharge(ctx, ledgerdb.ListWorkspacesOfUnknownChargeParams{
			MaxRows: unknownChargesNamed,
		})
		if err != nil {
			return fmt.Errorf("alloc: name the workspaces of unknown charge: %w", err)
		}

		for _, r := range rows {
			out.Named = append(out.Named, UnknownCharge{ID: r.ID, Name: r.Name, Owner: r.Owner, State: r.State})
		}

		return nil
	})

	return out, err
}
