package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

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

// admitAgainstTx holds reserved bytes more to limit, against what open workspaces' disks are charged
// (one owner's where ownerID is set, everyone's where it is 0) and, for the deployment's limit, what every
// golden's disk is (#516 stage 4); key and what name the limit and what it sums in a refusal.
func admitAgainstTx(ctx context.Context, q state.ReadOps, limit, reserved, ownerID int64, key, what string) error {
	byOwner := int64(0)
	if ownerID > 0 {
		byOwner = 1
	}

	sum, err := q.SumWorkspaceCharges(ctx, ledgerdb.SumWorkspaceChargesParams{ByOwner: byOwner, OwnerID: ownerID})
	if err != nil {
		return fmt.Errorf("alloc: sum what %s are charged: %w", what, err)
	}

	// A GOLDEN HAS NO OWNER: it counts against the deployment's limit alone.
	if ownerID == 0 {
		goldens, err := q.SumGoldenCharges(ctx)
		if err != nil {
			return fmt.Errorf("alloc: sum what goldens' disks are charged: %w", err)
		}

		if goldens.Unknown > 0 {
			rows, err := q.ListGoldensOfUnknownCharge(ctx, unknownChargesNamed)
			if err != nil {
				return fmt.Errorf("alloc: name the goldens of unknown charge: %w", err)
			}

			return fmt.Errorf("%w: %w: %d goldens' disks are a size this ledger cannot tell (%s): a listing of "+
				"each one's store that should have read it could not, so %s cannot be held to; remove it, or have "+
				"its store's host at wire %d or newer read it on its next pass", ErrWorkspaceRefused, ErrStorageCap,
				goldens.Unknown, unknownGoldenNames(rows, goldens.Unknown), key, GoldenDisksWireVersion)
		}

		// TWO SUMS PAST WHAT AN INT64 HOLDS ARE PAST ANY LIMIT: never added into a negative charge.
		if goldens.Charged > limit-min(sum.Charged, limit) {
			return fmt.Errorf("%w: %w: %s are charged %s and every golden's disk %s, past %s (%s)",
				ErrWorkspaceRefused, ErrStorageCap, what, config.ByteSize(sum.Charged).Approx(),
				config.ByteSize(goldens.Charged).Approx(), key, config.ByteSize(limit).Approx())
		}

		sum.Charged += goldens.Charged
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

	if ownerID == 0 {
		what += " and the goldens' disks held to it"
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
	// RefusedGoldens are the goldens failed because their node refused their build's root, which no later
	// build of their scope and shape has followed (#516 stage 4c), each with the command that asks for it
	// again; UnheldNodes the live nodes that build goldens below GoldenRootHoldWireVersion, by name and wire,
	// on which a build is admitted against nothing and charged only once its disk is read.
	RefusedGoldens []RefusedGolden
	UnheldNodes    []string
	// GoldensCharged is what every golden still holding its disk in a store is charged together where
	// its disk was read, GoldensUnknown how many are held to the limit at a size the ledger cannot tell,
	// and NamedGoldens the oldest of those (#516 stage 4): counted against server.workspaces.max_storage
	// alone.
	GoldensCharged, GoldensUnknown int64
	NamedGoldens                   []string
	// UnenforcedStores are the stores holding goldens not yet held to the limit: every golden of a store no
	// host at GoldenDisksWireVersion has listed, and an unread one no listing yet looked for.
	UnenforcedStores []UnenforcedStore
}

// Total is what the deployment's limit sums, every open workspace's disks and every golden's held to it,
// never added past what an int64 holds.
func (c StorageCharges) Total() int64 {
	if c.GoldensCharged > math.MaxInt64-c.Charged {
		return math.MaxInt64
	}

	return c.Charged + c.GoldensCharged
}

// UnenforcedStore is a store holding goldens not yet held to server.workspaces.max_storage (#516 stage 4):
// Goldens of them, and whether a host at GoldenDisksWireVersion has ever listed it (Listed): never, so none
// of its goldens is, or since, so these are unread ones no listing yet looked for.
type UnenforcedStore struct {
	Store   string
	Goldens int64
	Listed  bool
}

// String says the store, how many, and why.
func (u UnenforcedStore) String() string {
	if u.Listed {
		return fmt.Sprintf("%s: %d goldens with unread disks published or retired since its last listing, read "+
			"on its next", u.Store, u.Goldens)
	}

	return fmt.Sprintf("%s: %d goldens, held to the limit once a host of it at wire %d or newer lists it",
		u.Store, u.Goldens, GoldenDisksWireVersion)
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

		goldens, err := q.SumGoldenCharges(ctx)
		if err != nil {
			return fmt.Errorf("alloc: sum what goldens' disks are charged: %w", err)
		}

		out.GoldensCharged, out.GoldensUnknown = goldens.Charged, goldens.Unknown

		if goldens.Unknown > 0 {
			rows, err := q.ListGoldensOfUnknownCharge(ctx, unknownChargesNamed)
			if err != nil {
				return fmt.Errorf("alloc: name the goldens of unknown charge: %w", err)
			}

			out.NamedGoldens = []string{unknownGoldenNames(rows, goldens.Unknown)}
		}

		if goldens.Unenforced > 0 {
			stores, err := q.ListUnenforcedGoldenStores(ctx)
			if err != nil {
				return fmt.Errorf("alloc: read which stores' goldens are not yet held to the limit: %w", err)
			}

			for _, s := range stores {
				out.UnenforcedStores = append(out.UnenforcedStores, UnenforcedStore{Store: s.StoreID,
					Goldens: s.Goldens, Listed: s.Listed == 1})
			}
		}

		if out.RefusedGoldens, err = refusedGoldensTx(ctx, q); err != nil {
			return err
		}

		unheld, err := q.ListUnheldGoldenNodes(ctx, GoldenRootHoldWireVersion)
		if err != nil {
			return fmt.Errorf("alloc: read which nodes hold no golden build's root: %w", err)
		}

		for _, n := range unheld {
			out.UnheldNodes = append(out.UnheldNodes, fmt.Sprintf("%s (wire %d)", n.Name, n.WireVersion))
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

// GoldenDisksWireVersion is the oldest wire whose host of a store says each golden family's size as it
// lists the store (#516 stage 4): the listing that reads a golden whose disk no capture or find read, and
// that, once made of a store, holds its goldens' unread disks to server.workspaces.max_storage.
// nodeapi.VersionGoldenStorage mirrors it; a test holds the two equal.
const GoldenDisksWireVersion = 135

// GoldenListingProofWireVersion is the oldest wire whose host's listing of its store is held to the store the
// plane names and says it was whole (#516 stage 4b): the only listing a failed golden's family's absence from
// proves it gone. nodeapi.VersionGoldenListingProof mirrors it; a test holds the two equal.
const GoldenListingProofWireVersion = 136

// maxRootBytes is the largest a golden's disk is believed to be: past it a size is a node's mistake, not a
// disk, and is never charged as one.
const maxRootBytes = int64(1) << 50

// BelievableRootBytes says whether size can be a root's or a golden's disk: more than none, at most
// maxRootBytes, and whole sectors.
func BelievableRootBytes(size int64) bool {
	return size > 0 && size <= maxRootBytes && size%512 == 0
}

// unknownGoldenNames names rows, each as id (kind, state, scope, store), and says how many of total it
// left out.
func unknownGoldenNames(rows []ledgerdb.ListGoldensOfUnknownChargeRow, total int64) string {
	names := make([]string, 0, len(rows)+1)

	for i := range rows {
		kind := rows[i].Kind
		if kind == "" {
			kind = "repository"
		}

		names = append(names, fmt.Sprintf("%s (%s, %s, %s, in %s)", rows[i].ID, kind, rows[i].State, rows[i].Scope,
			rows[i].StoreID))
	}

	if more := total - int64(len(rows)); more > 0 {
		names = append(names, fmt.Sprintf("and %d more", more))
	}

	return strings.Join(names, ", ")
}

// UnreadGoldensOf is every golden of store whose disk is unread that a listing of the store should read
// and no listing yet marked (#516 stage 4): read before the listing is asked, and handed to
// RecordStoreListing with its answer, so a golden published or retired while it is answered is none it
// is held to.
func (a *Allocator) UnreadGoldensOf(ctx context.Context, store string) ([]string, error) {
	var ids []string

	err := a.db.View(ctx, func(tx querier) error {
		var err error

		ids, err = state.ReadQueries(tx).ListUnreadGoldensOfStore(ctx, store)

		return err
	})
	if err != nil {
		return nil, fmt.Errorf("alloc: read the unread goldens of %s: %w", store, err)
	}

	return ids, nil
}

// NodeBuildsIn says whether node's current registration is epoch, by the process incarnation, at wire, and
// builds goldens in store (#516 stage 4): what a reclaim of a family from store is held to before its
// answer proves the family gone. A node never registered is not, nor is a registration that named no
// process, whose word a process the plane still holds may be answering.
func (a *Allocator) NodeBuildsIn(ctx context.Context, node, incarnation string, epoch int64, store string,
	wire int,
) (bool, error) {
	held := false

	err := a.db.View(ctx, func(tx querier) error {
		reg, err := state.ReadQueries(tx).ReadNodeGoldenStore(ctx, node)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		if err != nil {
			return err
		}

		held = reg.Epoch == epoch && reg.GoldenStore == store && reg.WireVersion >= int64(wire) &&
			incarnation != "" && reg.Incarnation == incarnation

		return nil
	})
	if err != nil {
		return false, fmt.Errorf("alloc: read node %s's store: %w", node, err)
	}

	return held, nil
}

// RecordStoreListing records what node's registration epoch said, listing store at a wire that says each
// golden family's size, at listedAt (#516 stage 4): each family's size, sizes by its builder, on the
// goldens built in that store, only where more than was read before; that each family listed, every
// builder its whole answer named whatever deployment it said, is still in the store, which a failed golden's
// owes a proof it is gone of; that each of owed, the failed goldens FailedFamiliesOwingProof read before it was
// asked, whose family it does not hold, is gone (#516 stage 4b); that each golden of unread, the
// store's unread goldens as UnreadGoldensOf read them before the listing was asked, is still unread, so a
// listing that should have read it could not; and that the store was listed, which holds its goldens to
// server.workspaces.max_storage from then on. In one transaction, and only while epoch is the node's
// current registration, by the process incarnation, at GoldenDisksWireVersion or newer, and that
// registration builds in store: a node registered since may list another store, and its word on this
// one is none. Whether it was recorded is said; a size that is no size is refused.
func (a *Allocator) RecordStoreListing(ctx context.Context, node, incarnation string, epoch int64, store string,
	listedAt time.Time, unread []string, owed []FailedFamily, listed []string, sizes map[string]int64,
) (bool, error) {
	if node == "" || store == "" || epoch <= 0 || listedAt.IsZero() {
		return false, fmt.Errorf("alloc: a listing of %q by %q at epoch %d cannot be recorded", store, node, epoch)
	}

	for _, f := range owed {
		if f.Store != store || f.ID == "" || f.Builder == "" {
			return false, fmt.Errorf("alloc: a listing of %s cannot settle golden %q of %q", store, f.ID, f.Store)
		}
	}

	for _, builder := range listed {
		if builder == "" {
			return false, fmt.Errorf("alloc: a listing of %s named a golden family with no builder", store)
		}
	}

	for builder, size := range sizes {
		if builder == "" || !BelievableRootBytes(size) {
			return false, fmt.Errorf("alloc: golden family %q's disk in %s cannot be %d", builder, store, size)
		}
	}

	recorded := false

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		reg, err := state.ReadQueries(tx).ReadNodeGoldenStore(ctx, node)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		if err != nil {
			return fmt.Errorf("alloc: read node %s's store: %w", node, err)
		}

		if reg.Epoch != epoch || reg.GoldenStore != store || reg.WireVersion < GoldenDisksWireVersion ||
			incarnation == "" || reg.Incarnation != incarnation {
			return nil
		}

		// ONLY A REGISTRATION WHOSE LISTING IS HELD TO ITS STORE SETTLES ANYTHING (#516 stage 4b).
		if len(owed) > 0 && reg.WireVersion < GoldenListingProofWireVersion {
			owed = nil
		}

		q := state.WriteQueries(tx)

		// THE SIZES FIRST: a golden the listing read is never marked as one it could not.
		for builder, size := range sizes {
			if _, err := q.RecordGoldenDiskBytesByBuilder(ctx, ledgerdb.RecordGoldenDiskBytesByBuilderParams{
				Builder: builder, StoreID: store, DiskBytes: size,
			}); err != nil {
				return fmt.Errorf("alloc: record golden family %s's disk: %w", builder, err)
			}
		}

		// A FAILED BUILD'S FAMILY THE LISTING SAYS IS STILL THERE OWES A PROOF THAT IT IS GONE (#516 stage 4b): one
		// that failed before migration 178 owed nothing until now.
		held := make(map[string]bool, len(listed))

		for _, builder := range listed {
			held[builder] = true

			if _, err := q.MarkFailedFamilyPresent(ctx, ledgerdb.MarkFailedFamilyPresentParams{
				Builder: builder, StoreID: store,
			}); err != nil {
				return fmt.Errorf("alloc: mark golden family %s present: %w", builder, err)
			}
		}

		// ONE THE LISTING DOES NOT HOLD IS GONE: the store's whole pool, answered whole, by the registration that
		// builds in it, asked after the golden's builder was proved gone, so nothing could have made it since.
		for _, f := range owed {
			if held[f.Builder] {
				continue
			}

			if _, err := q.SettleFailedFamily(ctx, ledgerdb.SettleFailedFamilyParams{
				ID: f.ID, Builder: f.Builder, StoreID: store,
			}); err != nil {
				return fmt.Errorf("alloc: settle golden %s's family: %w", f.ID, err)
			}
		}

		for _, id := range unread {
			if _, err := q.MarkGoldenListingUnread(ctx, ledgerdb.MarkGoldenListingUnreadParams{
				ID: id, StoreID: store,
			}); err != nil {
				return fmt.Errorf("alloc: mark golden %s unread by its store's listing: %w", id, err)
			}
		}

		if err := q.RecordGoldenStoreListing(ctx, ledgerdb.RecordGoldenStoreListingParams{
			StoreID: store, Node: node, ListedAt: ts(listedAt),
		}); err != nil {
			return fmt.Errorf("alloc: record that %s listed %s: %w", node, store, err)
		}

		recorded = true

		return nil
	})

	return recorded, err
}

// FailedFamily is a failed golden whose family is owed a proof that it is gone (#516 stage 4b): its builder,
// which names the family, and the store it was built in.
type FailedFamily struct {
	ID, Builder, Store string
}

// FailedFamiliesOwingProof is the failed goldens of store whose family is owed a proof that it is gone and whose
// builder is proved gone (#516 stage 4b): read before a listing of the store is asked, and handed to
// RecordStoreListing with its answer, which settles each whose family it does not hold.
func (a *Allocator) FailedFamiliesOwingProof(ctx context.Context, store string) ([]FailedFamily, error) {
	var out []FailedFamily

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListFailedFamiliesOwingProof(ctx, store)
		if err != nil {
			return fmt.Errorf("alloc: list the failed goldens of %s owing their family's proof: %w", store, err)
		}

		for i := range rows {
			out = append(out, FailedFamily{ID: rows[i].ID, Builder: rows[i].BuilderCompute, Store: store})
		}

		return nil
	})

	return out, err
}

// GoldenRootHoldWireVersion is the oldest wire whose node holds a golden build's root to what it reserved and to
// the store it was placed in, refusing before anything is cloned a root past it or another store (#516 stage 4c):
// the wire a build is admitted against server.workspaces.max_storage at. nodeapi.VersionGoldenRootHold mirrors
// it; a test holds the two equal.
const GoldenRootHoldWireVersion = 137

// admitGoldenBuildTx is what req's build, placed on a node of caps, reserves, admitted against the deployment's
// limit, and whether its node holds its root to it (#516 stage 4c): under that limit, for every kind but a
// browser golden's, on a node at GoldenRootHoldWireVersion, the most of its requested root size, the largest disk
// read of a golden of its image in its store, and what a refusal last said its image's root is there, its
// requested size read as its store provisions it (config.ByteSize.WholeMiB); otherwise nothing, and nothing held.
// In the transaction that places it.
func (a *Allocator) admitGoldenBuildTx(ctx context.Context, tx querier, req *GoldenBuildRequest,
	caps workspaceCaps,
) (int64, bool, error) {
	if a.storage.Deployment <= 0 || req.Kind == workspace.GoldenBrowser || caps.wire < GoldenRootHoldWireVersion {
		return 0, false, nil
	}

	q := state.ReadQueries(tx)

	floor, err := q.ReadGoldenDiskFloor(ctx, ledgerdb.ReadGoldenDiskFloorParams{StoreID: caps.store, Image: req.Image})
	if err != nil {
		return 0, false, fmt.Errorf("alloc: read the disks of %s's goldens in %s: %w", req.Image, caps.store, err)
	}

	said, err := q.ReadGoldenRootSize(ctx, ledgerdb.ReadGoldenRootSizeParams{StoreID: caps.store, Image: req.Image})
	if err != nil {
		return 0, false, fmt.Errorf("alloc: read what %s's root is in %s: %w", req.Image, caps.store, err)
	}

	reserved := max(req.Disk.WholeMiB(), floor, said)

	if err := admitAgainstTx(ctx, q, a.storage.Deployment, reserved, 0, "server.workspaces.max_storage",
		"every open workspace's disks"); err != nil {
		return 0, false, fmt.Errorf("a golden build of %s reserving %s: %w", req.Image,
			config.ByteSize(reserved).Approx(), err)
	}

	return reserved, true, nil
}

// RootRefusal is what a golden build's node said refusing its root before anything was cloned (#516 stage 4c):
// for a root past its reservation, the generation its image resolved to and the size that generation's root
// needs; nothing for a refusal of its store or its provider.
type RootRefusal struct {
	Generation string
	Bytes      int64
}

// RefuseGoldenBuildForRoot records, in one transaction, that compute id, a golden's builder at epoch, was
// refused by its node for its root before anything was cloned (#516 stage 4c): the builder refused, ending its
// charge; its golden failed with detail, owing no proof its family is gone; and a size the refusal said
// recorded as its image's root in the golden's store, by the generation it resolved, for the next build of the
// image to reserve. The size is recorded only while the builder's node is registered by the process the
// build was handed to (its holder incarnation), at GoldenRootHoldWireVersion, in that store: what any other
// said is no word on that store. Whether it was recorded is said.
func (a *Allocator) RefuseGoldenBuildForRoot(ctx context.Context, id string, epoch int64, reason string,
	refusal RootRefusal, detail string,
) (bool, error) {
	if !rootRefusalReasons[reason] {
		return false, fmt.Errorf("alloc: %q is no reason a build's root is refused for", reason)
	}

	if refusal.Bytes != 0 && (refusal.Generation == "" || !BelievableRootBytes(refusal.Bytes)) {
		return false, fmt.Errorf("alloc: a root refusal of generation %q at %d bytes is none", refusal.Generation,
			refusal.Bytes)
	}

	recorded := false

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		recorded = false

		q := state.WriteQueries(tx)

		c, err := readComputeTx(ctx, q, id)
		if err != nil {
			return err
		}

		if c.Kind != workspace.KindGoldenBuild || c.GoldenID == "" {
			return fmt.Errorf("alloc: compute %s is no golden's builder", id)
		}

		if c.Epoch != epoch {
			return fmt.Errorf("%w: compute %s is at epoch %d, not %d", ErrFenced, id, c.Epoch, epoch)
		}

		if !computeMayMove(c.Phase, workspace.PhaseRefused) {
			return fmt.Errorf("%w: compute %s: %s -> %s", ErrBadTransition, id, c.Phase, workspace.PhaseRefused)
		}

		golden, err := readGoldenTx(ctx, q, c.GoldenID)
		if err != nil {
			return err
		}

		if refusal.Bytes > 0 {
			reg, err := state.ReadQueries(tx).ReadNodeGoldenStore(ctx, c.Node)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("alloc: read node %s's store: %w", c.Node, err)
			}

			if err == nil && c.HolderIncarnation != "" && reg.Incarnation == c.HolderIncarnation &&
				reg.GoldenStore == golden.StoreID && reg.WireVersion >= GoldenRootHoldWireVersion {
				if err := q.RecordGoldenRootSize(ctx, ledgerdb.RecordGoldenRootSizeParams{
					StoreID: golden.StoreID, Generation: refusal.Generation, Image: golden.Image,
					Bytes: refusal.Bytes, Node: c.Node, RecordedAt: ts(a.now()),
				}); err != nil {
					return fmt.Errorf("alloc: record %s's root in %s: %w", refusal.Generation, golden.StoreID, err)
				}

				recorded = true
			}
		}

		// WHAT ASKS FOR IT AGAIN, and whether that reserves what its node said: only a size recorded is one. The
		// command comes first and what it cannot repeat is billet check's to say, so a detail bounded to the
		// ledger's length loses its notes before its command.
		full := detail

		cmd := GoldenBuildCommand(&golden)
		if cmd != "" {
			full += "; ask for it again with " + cmd
		} else if golden.Kind == workspace.GoldenRunner {
			full += "; its tier's controller asks for it again"
		}

		if recorded {
			full += "; the next build of its image reserves what its node said"
		}

		if cmd != "" {
			full += "; billet check names the flags that command cannot repeat"
		}

		// THE GOLDEN FIRST, so the builder's end finds it failed and fails it no other way.
		if _, err := q.FailGoldenForRoot(ctx, ledgerdb.FailGoldenForRootParams{
			ID: golden.ID, Detail: boundDetail(full), Reason: reason, Bytes: refusal.Bytes,
		}); err != nil {
			return fmt.Errorf("alloc: fail golden %s for its root: %w", golden.ID, err)
		}

		c.Phase, c.Detail, c.GoneAt = workspace.PhaseRefused, boundDetail(full), ts(a.now())

		if _, err := setComputeTx(ctx, q, c); err != nil {
			return err
		}

		return a.afterComputeEndedTx(ctx, q, c)
	})

	return recorded, err
}

// rootRefusalReasons are the wire's closed words a build's root is refused for, and so failed (#516 stage 4c).
var rootRefusalReasons = map[string]bool{
	"root_over_reservation": true, "store_mismatch": true, "root_unheld": true,
}

// RefusedGolden is a golden failed because its node refused its build's root (#516 stage 4c), which no later
// build of its scope has followed: what billet check names, with the command that asks for it again.
type RefusedGolden struct {
	ID, Scope, Image, Store string
	Kind                    workspace.GoldenKind
	VCPU                    int
	Memory                  config.ByteSize
	Needed, Reserved        int64
	// Reason is why its node refused its root, in the wire's closed words; Learned whether a size its node said
	// is recorded for its image in its store at Needed or more, which the next build of it reserves.
	Reason  string
	Learned bool
	// Command is what asks for it again (GoldenBuildCommand), with the flags it cannot repeat named, empty for
	// a tier's runner golden, which its controller asks again itself.
	Command string
}

// goldenBuildCommandCaveat is what GoldenBuildCommand cannot say: a golden records neither the ref its
// declaration was read at nor whether its network was named by flags.
const goldenBuildCommandCaveat = " (adding the --ref, and any --egress, --preview-port, --empty-network, " +
	"--egress-level or --package-managers, its first build was asked with)"

// GoldenBuildCommand is the operator's command that asks for g's build again (#516 stage 4c): its kind, scope,
// image and shape, and --plain for a repository's golden of its image alone; empty for a tier's runner golden,
// which the control plane asks again itself.
func GoldenBuildCommand(g *workspace.Golden) string {
	shape := fmt.Sprintf("--image %s --vcpu %d --memory %s", g.Image, g.VCPU, g.Memory)

	switch g.Kind {
	case workspace.GoldenBase:
		return "billet workspaces goldens build --base " + shape
	case workspace.GoldenBrowser:
		return "billet workspaces goldens build --browser " + shape
	case workspace.GoldenRepository:
		cmd := "billet workspaces goldens build --scope " + g.Scope + " " + shape
		if g.Application == "" {
			cmd += " --plain"
		}

		// A NAME CAN NAME ANOTHER REPOSITORY SINCE: the one it was built for is said by GitHub's id.
		if g.RepositoryID > 0 {
			cmd += fmt.Sprintf(" (for repository id %d, which that name must still name)", g.RepositoryID)
		}

		return cmd
	default:
		return ""
	}
}

// goldensRefusedNamed bounds how many refused goldens billet check names.
const goldensRefusedNamed = 10

// refusedGoldensTx is the goldens failed because their node refused their build's root that no later build
// of their scope and shape has followed (#516 stage 4c), oldest first.
func refusedGoldensTx(ctx context.Context, q state.ReadOps) ([]RefusedGolden, error) {
	rows, err := q.ListGoldensRefusedForRoot(ctx, goldensRefusedNamed)
	if err != nil {
		return nil, fmt.Errorf("alloc: list the goldens refused for their root: %w", err)
	}

	out := make([]RefusedGolden, 0, len(rows))

	for i := range rows {
		g := RefusedGolden{ID: rows[i].ID, Scope: rows[i].Scope, Image: rows[i].Image,
			Store: rows[i].StoreID, Kind: workspace.GoldenKind(rows[i].Kind), VCPU: int(rows[i].Vcpu),
			Memory: config.ByteSize(rows[i].Memory), Needed: rows[i].RefusedRootBytes,
			Reserved: rows[i].ReservedBytes, Reason: rows[i].RefusedReason}

		if g.Needed > 0 {
			said, err := q.ReadGoldenRootSize(ctx, ledgerdb.ReadGoldenRootSizeParams{StoreID: g.Store, Image: g.Image})
			if err != nil {
				return nil, fmt.Errorf("alloc: read what %s's root is in %s: %w", g.Image, g.Store, err)
			}

			g.Learned = said >= g.Needed
		}

		if cmd := GoldenBuildCommand(&workspace.Golden{Kind: g.Kind, Scope: g.Scope, Image: g.Image,
			VCPU: g.VCPU, Memory: g.Memory, Application: rows[i].Application,
			RepositoryID: rows[i].RepositoryID}); cmd != "" {
			g.Command = cmd + goldenBuildCommandCaveat
		}
		out = append(out, g)
	}

	return out, nil
}

// GoldensRefusedForRoot is refusedGoldensTx's answer, read on its own.
func (a *Allocator) GoldensRefusedForRoot(ctx context.Context) ([]RefusedGolden, error) {
	var out []RefusedGolden

	err := a.db.View(ctx, func(tx querier) error {
		var err error

		out, err = refusedGoldensTx(ctx, state.ReadQueries(tx))

		return err
	})

	return out, err
}

// FailPlacedGoldenBuild fails golden id's build, whose builder compute is still placed at epoch, never handed to
// any node, with detail, in one transaction (#516 stage 4c): the builder refused, ending its charge, and the
// golden failed owing no proof its family is gone, since nothing of it was started; a reservation it took ends
// with it. A golden failed meanwhile (cancelled) keeps its detail and owes nothing either. A builder no longer
// placed is refused (ErrBadTransition), for its caller to fail the golden the conservative way.
func (a *Allocator) FailPlacedGoldenBuild(ctx context.Context, id string, epoch int64, detail string) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		c, err := readComputeTx(ctx, q, id)
		if err != nil {
			return err
		}

		if c.Kind != workspace.KindGoldenBuild || c.GoldenID == "" {
			return fmt.Errorf("alloc: compute %s is no golden's builder", id)
		}

		if c.Epoch != epoch {
			return fmt.Errorf("%w: compute %s is at epoch %d, not %d", ErrFenced, id, c.Epoch, epoch)
		}

		if c.Phase != workspace.PhasePlaced {
			return fmt.Errorf("%w: compute %s is %s, not placed", ErrBadTransition, id, c.Phase)
		}

		if _, err := q.FailPlacedGoldenBuild(ctx, ledgerdb.FailPlacedGoldenBuildParams{
			ID: c.GoldenID, Detail: boundDetail(detail),
		}); err != nil {
			return fmt.Errorf("alloc: fail golden %s: %w", c.GoldenID, err)
		}

		c.Phase, c.Detail, c.GoneAt = workspace.PhaseRefused, boundDetail(detail), ts(a.now())

		if _, err := setComputeTx(ctx, q, c); err != nil {
			return err
		}

		return a.afterComputeEndedTx(ctx, q, c)
	})
}

// StorageTotals is what server.workspaces.max_storage sums now, every open workspace's disks and every golden's
// together, and how many of those charges are a size the ledger cannot tell, read alone (#516 stage 4c): what
// a build held for storage is let go on, without the report billet check reads.
func (a *Allocator) StorageTotals(ctx context.Context) (int64, int64, error) {
	var charged, unknown int64

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		sum, err := q.SumWorkspaceCharges(ctx, ledgerdb.SumWorkspaceChargesParams{})
		if err != nil {
			return fmt.Errorf("alloc: sum what open workspaces' checkouts are charged: %w", err)
		}

		goldens, err := q.SumGoldenCharges(ctx)
		if err != nil {
			return fmt.Errorf("alloc: sum what goldens' disks are charged: %w", err)
		}

		charged = StorageCharges{Charged: sum.Charged, GoldensCharged: goldens.Charged}.Total()
		unknown = sum.Unknown + goldens.Unknown

		return nil
	})

	return charged, unknown, err
}
