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

// A WORKSPACE COMPUTE'S CEPHFS HOME KEY IS OWED ITS REVOCATION (#1157, #1214). The control
// plane authorizes a key per compute for its owner's home, and records the obligation
// first, so no key exists that no row names; the key is revoked by the control plane
// once its compute is proved gone, never on a timer and never by trusting a node to.

// ComputeHome is one place a compute's key to its owner's home may have been given.
type ComputeHome struct {
	Compute   string
	Place     string
	Workspace string
	Backend   string
	Org       int64
	User      int64
	// Entity is the cephx name the key was authorized under.
	Entity string
	// Revoked says the key's absence at Place was proved.
	Revoked    bool
	RecordedAt string
	RevokedAt  string
	// RevokedBy is the operator who revoked it by hand (#1280), "" for the control plane's own revocation.
	RevokedBy string
}

// OwedComputeHome is a key still owed its revocation, with what the ledger holds of its compute.
type OwedComputeHome struct {
	ComputeHome
	// Phase is the compute's, "" where the ledger holds no such compute.
	Phase workspace.Phase
}

// ErrComputeHomeRefused is an obligation refused before any key is given: its compute is
// not a charged workspace VMM, so no key may be authorized for it.
var ErrComputeHomeRefused = errors.New("alloc: a home's key is given only to a charged workspace VMM")

// RecordComputeHome records, before a key is authorized, that compute's key to its
// owner's CephFS home may be given at place. Asking again is the same record; a record
// already revoked is never made owed again.
func (a *Allocator) RecordComputeHome(ctx context.Context, compute, place, entity string, org, user int64) error {
	switch {
	case strings.TrimSpace(place) == "":
		return fmt.Errorf("%w: it names no place", ErrComputeHomeRefused)
	case strings.TrimSpace(entity) == "":
		return fmt.Errorf("%w: it names no entity", ErrComputeHomeRefused)
	case org <= 0 || user <= 0:
		return fmt.Errorf("%w: its owner is not GitHub's organisation and user by positive ids", ErrComputeHomeRefused)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		// NO KEY UNDER A REMOVAL (#1465), decided in the transaction that would record it: a
		// removal refuses while a key is owed, and a key recorded after its admission would
		// outlive the home, beyond anything of billet's to revoke.
		open, err := q.ReadOpenHomeRemoval(ctx, ledgerdb.ReadOpenHomeRemovalParams{OrgID: org, UserID: user})

		switch {
		case err == nil:
			return fmt.Errorf("%w: removal %s", ErrHomeRemovalOpen, open.ID)
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: read owner %d/%d's open home removal: %w", org, user, err)
		}

		c, err := readComputeTx(ctx, q, compute)
		if err != nil {
			return err
		}

		// CHARGED, AND A WORKSPACE'S: a compute proved gone may already have had its key
		// revoked, so none is authorized for it again.
		if c.Kind != workspace.KindWorkspace || !c.Phase.Charged() {
			return fmt.Errorf("%w: compute %s is a %s, %s", ErrComputeHomeRefused, compute, c.Kind, c.Phase)
		}

		if err := q.InsertComputeHome(ctx, ledgerdb.InsertComputeHomeParams{
			ComputeID: compute, Place: place, WorkspaceID: c.WorkspaceID, Backend: config.HomesCephFS,
			OwnerOrg: org, OwnerUser: user, Entity: entity, RecordedAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: record compute %s's home at %s: %w", compute, place, err)
		}

		// THE OWNER AND THE ENTITY ARE THE ONES RECORDED FIRST: a second record for the same
		// place naming another would be a key no row could revoke by its name.
		rows, err := q.ListComputeHomes(ctx, compute)
		if err != nil {
			return fmt.Errorf("alloc: read compute %s's homes: %w", compute, err)
		}

		for i := range rows {
			if r := &rows[i]; r.Place == place && (r.OwnerOrg != org || r.OwnerUser != user || r.Entity != entity) {
				return fmt.Errorf("%w: compute %s's home at %s is recorded for %d/%d as %s, not %d/%d as %s",
					ErrComputeHomeRefused, compute, place, r.OwnerOrg, r.OwnerUser, r.Entity, org, user, entity)
			}
		}

		return nil
	})
}

// ErrComputeHomeNotOwed is a key whose record is not owed, or not there: a start or a renewal that asks for it no
// longer may give it, since its compute's key was revoked, or was never recorded at that place.
var ErrComputeHomeNotOwed = errors.New("the compute's key to its home is not owed, so it may not be given")

// ProveComputeHomeOwed is nil while a start or a renewal may still change compute's home on the cluster and give its
// key at place (#2244): in a write transaction, which holds the controller's claim at its epoch (a controller that
// lost it is refused), no removal of org/user's home is open, compute is still charged, and its key's record at
// place is there, owed, for org/user as entity. A successor that revoked the key, or a removal admitted since, is
// what a stale start or renewal across a controller's handover finds here before each change it would make.
func (a *Allocator) ProveComputeHomeOwed(ctx context.Context, compute, place, entity string, org, user int64) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		open, err := q.ReadOpenHomeRemoval(ctx, ledgerdb.ReadOpenHomeRemovalParams{OrgID: org, UserID: user})

		switch {
		case err == nil:
			return fmt.Errorf("%w: removal %s", ErrHomeRemovalOpen, open.ID)
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("alloc: read owner %d/%d's open home removal: %w", org, user, err)
		}

		c, err := readComputeTx(ctx, q, compute)
		if err != nil {
			return err
		}

		if c.Kind != workspace.KindWorkspace || !c.Phase.Charged() {
			return fmt.Errorf("%w: compute %s is a %s, %s", ErrComputeHomeNotOwed, compute, c.Kind, c.Phase)
		}

		rows, err := q.ListComputeHomes(ctx, compute)
		if err != nil {
			return fmt.Errorf("alloc: read compute %s's homes: %w", compute, err)
		}

		for i := range rows {
			if r := &rows[i]; r.Place == place && r.State == "owed" && r.OwnerOrg == org && r.OwnerUser == user &&
				r.Entity == entity {
				return nil
			}
		}

		return fmt.Errorf("%w: compute %s at %s", ErrComputeHomeNotOwed, compute, place)
	})
}

// ComputeHomes is every place compute's key was recorded as may be given.
func (a *Allocator) ComputeHomes(ctx context.Context, compute string) ([]ComputeHome, error) {
	var out []ComputeHome

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListComputeHomes(ctx, compute)
		if err != nil {
			return fmt.Errorf("alloc: read compute %s's homes: %w", compute, err)
		}

		out = computeHomesFrom(rows)

		return nil
	})

	return out, err
}

// OwedClosedComputeHomes is every key still owed its revocation whose compute is proved
// gone, oldest first.
func (a *Allocator) OwedClosedComputeHomes(ctx context.Context) ([]ComputeHome, error) {
	var out []ComputeHome

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListOwedClosedComputeHomes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the homes' keys owed their revocation: %w", err)
		}

		out = computeHomesFrom(rows)

		return nil
	})

	return out, err
}

// AllOwedComputeHomes is every key still owed its revocation, whatever its compute, oldest first (#1280).
func (a *Allocator) AllOwedComputeHomes(ctx context.Context) ([]OwedComputeHome, error) {
	var out []OwedComputeHome

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListOwedComputeHomes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the homes' keys owed their revocation: %w", err)
		}

		out = make([]OwedComputeHome, 0, len(rows))

		for i := range rows {
			r := &rows[i]
			out = append(out, OwedComputeHome{Phase: workspace.Phase(r.Phase),
				ComputeHome: ComputeHome{Compute: r.ComputeID, Place: r.Place, Workspace: r.WorkspaceID,
					Backend: r.Backend, Org: r.OwnerOrg, User: r.OwnerUser, Entity: r.Entity, RecordedAt: r.RecordedAt}})
		}

		return nil
	})

	return out, err
}

// SettledComputeHomes is the newest limit keys an operator revoked by hand and had recorded (#1280).
func (a *Allocator) SettledComputeHomes(ctx context.Context, limit int) ([]ComputeHome, error) {
	var out []ComputeHome

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListSettledComputeHomes(ctx, int64(limit))
		if err != nil {
			return fmt.Errorf("alloc: list the homes' keys settled by hand: %w", err)
		}

		out = computeHomesFrom(rows)

		return nil
	})

	return out, err
}

// OwedComputeHomes counts the keys still owed their revocation, whatever their compute.
func (a *Allocator) OwedComputeHomes(ctx context.Context) (int64, error) {
	var n int64

	err := a.db.View(ctx, func(tx querier) error {
		var err error

		n, err = state.ReadQueries(tx).CountOwedComputeHomes(ctx)
		if err != nil {
			return fmt.Errorf("alloc: count the homes' keys owed their revocation: %w", err)
		}

		return nil
	})

	return n, err
}

// OwedComputeHomesOf counts the keys to one owner's home still owed their revocation.
func (a *Allocator) OwedComputeHomesOf(ctx context.Context, org, user int64) (int64, error) {
	var n int64

	err := a.db.View(ctx, func(tx querier) error {
		var err error

		n, err = state.ReadQueries(tx).CountOwedComputeHomesOfOwner(ctx, ledgerdb.CountOwedComputeHomesOfOwnerParams{
			OwnerOrg: org, OwnerUser: user})
		if err != nil {
			return fmt.Errorf("alloc: count owner %d/%d's owed home keys: %w", org, user, err)
		}

		return nil
	})

	return n, err
}

// MarkComputeHomeRevoked records compute's key proved revoked at place, which is refused
// while its compute is not proved gone: a revocation is the compute's proof's to follow. A key the
// ledger forgot (RecordForgottenHomeKeys), whose row names no workspace, has no compute to ask.
func (a *Allocator) MarkComputeHomeRevoked(ctx context.Context, compute, place string) error {
	_, err := a.revokeComputeHome(ctx, compute, place, "")

	return err
}

// SettleComputeHome is MarkComputeHomeRevoked for a key by revoked by hand where the control plane no longer reaches
// (#1280), once its caller proved the key gone at place. It answers whether the key was still owed: one recorded
// revoked meanwhile keeps who revoked it.
func (a *Allocator) SettleComputeHome(ctx context.Context, compute, place, by string) (bool, error) {
	if by = strings.TrimSpace(by); by == "" || len(by) > MaxHomeRemovalAsker {
		return false, fmt.Errorf("alloc: a home's key settled by hand names who settled it, in at most %d bytes",
			MaxHomeRemovalAsker)
	}

	return a.revokeComputeHome(ctx, compute, place, by)
}

func (a *Allocator) revokeComputeHome(ctx context.Context, compute, place, by string) (bool, error) {
	var owed bool

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		c, err := readComputeTx(ctx, q, compute)

		switch {
		case errors.Is(err, ErrComputeNotFound):
			if err := provedForgotten(ctx, q, compute, place, err); err != nil {
				return err
			}
		case err != nil:
			return err
		case c.Phase.Charged():
			return fmt.Errorf("%w: compute %s is %s, so its home's key is not revoked", ErrNoProof, compute, c.Phase)
		}

		n, err := q.MarkComputeHomeRevoked(ctx, ledgerdb.MarkComputeHomeRevokedParams{
			ComputeID: compute, Place: place, RevokedAt: ts(a.now()), RevokedBy: by,
		})
		if err != nil {
			return fmt.Errorf("alloc: record compute %s's home revoked at %s: %w", compute, place, err)
		}

		owed = n > 0

		return nil
	})

	return owed && err == nil, err
}

// provedForgotten is nil where compute's row at place names no workspace, as only a forgotten
// key's does, and notFound otherwise.
func provedForgotten(ctx context.Context, q state.ReadOps, compute, place string, notFound error) error {
	rows, err := q.ListComputeHomes(ctx, compute)
	if err != nil {
		return fmt.Errorf("alloc: read compute %s's homes: %w", compute, err)
	}

	for i := range rows {
		if rows[i].Place == place && rows[i].WorkspaceID == "" {
			return nil
		}
	}

	return notFound
}

func computeHomesFrom(rows []ledgerdb.WorkspaceComputeHome) []ComputeHome {
	out := make([]ComputeHome, 0, len(rows))

	for i := range rows {
		r := &rows[i]
		out = append(out, ComputeHome{Compute: r.ComputeID, Place: r.Place, Workspace: r.WorkspaceID,
			Backend: r.Backend, Org: r.OwnerOrg, User: r.OwnerUser, Entity: r.Entity, Revoked: r.State == "revoked",
			RecordedAt: r.RecordedAt, RevokedAt: r.RevokedAt, RevokedBy: r.RevokedBy})
	}

	return out
}
