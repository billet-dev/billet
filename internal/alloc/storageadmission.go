package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
	"github.com/billet-dev/billet/internal/workspace"
)

// ErrStorageCap is a workspace refused for storage (#516, ADR-017): a create or a fork that would
// take what open workspaces' disks (each one's checkout and root) are charged past server.workspaces.max_storage or one
// owner's past max_storage_per_owner, or that either would be judged against while a charge it sums
// cannot be told, since unknown headroom is not headroom. It wraps nothing of an existing
// workspace's: no work is touched to refuse it.
var ErrStorageCap = errors.New("the storage workspaces' disks may be charged is used up, or cannot be told")

// StorageLimits are server.workspaces' bounds on what open workspaces' disks (each one's checkout and
// root) are charged together (Deployment) and one owner's (PerOwner), in bytes; zero is no bound.
type StorageLimits struct {
	Deployment, PerOwner int64
}

// Bounds says whether either limit bounds anything.
func (l StorageLimits) Bounds() bool { return l.Deployment > 0 || l.PerOwner > 0 }

// ReadsGoldenDisk says whether, under these limits, a golden of kind is built only on a host whose capture
// reads its disk (RootBytesGoldenWireVersion, #516): one a workspace is created from, under a limit.
func (l StorageLimits) ReadsGoldenDisk(kind workspace.GoldenKind) bool {
	return l.Bounds() && (kind == workspace.GoldenRepository || kind == workspace.GoldenBase)
}

// WithStorageLimits bounds what open workspaces' checkouts are charged (#516); the zero value bounds
// nothing.
func WithStorageLimits(limits StorageLimits) Option {
	return func(a *Allocator) { a.storage = limits }
}

// unknownChargesNamed is how many workspaces of unknown charge a refusal names.
const unknownChargesNamed = 5

// admitStorageTx refuses a workspace whose checkout node would create, reserved at reserved bytes,
// restored from golden for its root, where a storage limit is set and it would pass it, or where it,
// or anything the limit sums, is a charge that cannot be told. ownerID is its owner's GitHub id,
// owner its login; an owner with no id is held to the deployment's limit alone. In the transaction
// that records the workspace.
func (a *Allocator) admitStorageTx(ctx context.Context, q state.ReadOps, ownerID int64, owner, node string,
	reserved int64, golden workspace.Golden,
) error {
	if a.storage.Deployment <= 0 && a.storage.PerOwner <= 0 {
		return nil
	}

	// ITS OWN CHARGE FIRST: a node that did not say the size it creates a checkout at, or a golden
	// whose disk no find has read, gives it one that cannot be told.
	if reserved <= 0 {
		return fmt.Errorf("%w: %w: node %s did not say the size it creates a workspace's checkout at, so this "+
			"workspace's charge cannot be told, and server.workspaces bounds storage; upgrade the node",
			ErrWorkspaceRefused, ErrStorageCap, node)
	}

	if golden.DiskBytes <= 0 {
		return fmt.Errorf("%w: %w: golden %s's disk has not been read, so the root of a workspace restored from "+
			"it is a size this ledger cannot tell, and server.workspaces bounds storage; a find of a running "+
			"workspace of it, or of a build of it, reads it", ErrWorkspaceRefused, ErrStorageCap, golden.ID)
	}

	reserved += golden.DiskBytes

	if a.storage.Deployment > 0 {
		if err := admitAgainstTx(ctx, q, a.storage.Deployment, reserved, 0, "server.workspaces.max_storage",
			"every open workspace's disks"); err != nil {
			return err
		}
	}

	if a.storage.PerOwner > 0 && ownerID > 0 {
		if err := admitAgainstTx(ctx, q, a.storage.PerOwner, reserved, ownerID,
			"server.workspaces.max_storage_per_owner", owner+"'s open workspaces' disks"); err != nil {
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
			"held to; resume or start each on a node at wire 134 or newer so its checkout and its golden's disk are read, or remove it", ErrWorkspaceRefused,
			ErrStorageCap, sum.Unknown, what, unknownNames(rows, sum.Unknown), key)
	}

	if sum.Charged > limit || reserved > limit-sum.Charged {
		return fmt.Errorf("%w: %w: %s are charged %s, and this workspace's %s more would pass %s (%s)",
			ErrWorkspaceRefused, ErrStorageCap, what, config.ByteSize(sum.Charged).Approx(),
			config.ByteSize(reserved).Approx(), key, config.ByteSize(limit).Approx())
	}

	return nil
}

// unknownName names one workspace of unknown charge, and, where it is its root's, its golden.
func unknownName(id, name, owner, phase, golden string, rootUnknown bool) string {
	if rootUnknown {
		return fmt.Sprintf("%s (%s, %s's, %s, golden %s's disk not read)", id, name, owner, phase, golden)
	}

	return fmt.Sprintf("%s (%s, %s's, %s)", id, name, owner, phase)
}

// unknownNames names rows, each as id (name, owner, state), and says how many of total it left
// out.
func unknownNames(rows []ledgerdb.ListWorkspacesOfUnknownChargeRow, total int64) string {
	names := make([]string, 0, len(rows))

	for _, r := range rows {
		names = append(names, unknownName(r.ID, r.Name, r.Owner, r.State, r.GoldenID, r.RootUnknown == 1))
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
	// UnreadGoldens are the published goldens a workspace is created from (a repository's and the
	// base) whose disk no capture or find has read, from which a storage limit refuses every create.
	UnreadGoldens []string
}

// UnknownCharge is a workspace charged a size the ledger cannot tell: its checkout's, or, where
// RootUnknown, its root's, its golden's disk not read.
type UnknownCharge struct {
	ID, Name, Owner, State, Golden string
	RootUnknown                    bool
}

// String names the workspace as a refusal does.
func (u UnknownCharge) String() string {
	return unknownName(u.ID, u.Name, u.Owner, u.State, u.Golden, u.RootUnknown)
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

		published, err := q.ListPublishedGoldens(ctx)
		if err != nil {
			return fmt.Errorf("alloc: read which goldens' disks are read: %w", err)
		}

		for i := range published {
			g := goldenFrom(published[i])
			if g.DiskBytes <= 0 && (g.Kind == workspace.GoldenRepository || g.Kind == workspace.GoldenBase) {
				out.UnreadGoldens = append(out.UnreadGoldens, g.ID)
			}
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
			out.Named = append(out.Named, UnknownCharge{ID: r.ID, Name: r.Name, Owner: r.Owner, State: r.State,
				Golden: r.GoldenID, RootUnknown: r.RootUnknown == 1})
		}

		return nil
	})

	return out, err
}

// RecordGoldenDiskBytes records the size a find read golden id's disk at (#516), from the root of a
// VMM restored from it or of the build that made it, as the root charge of every workspace of it. An
// observation, recorded without moving any epoch and only when it differs; a size that is no size is
// refused.
func (a *Allocator) RecordGoldenDiskBytes(ctx context.Context, id string, size int64) error {
	if size <= 0 {
		return fmt.Errorf("alloc: golden %s's disk cannot be recorded at %d bytes", id, size)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := state.WriteQueries(tx).RecordGoldenDiskBytes(ctx, ledgerdb.RecordGoldenDiskBytesParams{
			ID: id, DiskBytes: size,
		}); err != nil {
			return fmt.Errorf("alloc: record the size of golden %s's disk: %w", id, err)
		}

		return nil
	})
}
