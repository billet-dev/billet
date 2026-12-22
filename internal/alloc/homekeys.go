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
)

// A HOME'S KEY THE LEDGER FORGOT (#1279). Every key is recorded owed before it is made
// (RecordComputeHome), so one the cluster lists that a ledger read AFTER the listing does not
// name was made after the archive that ledger was restored from, and nothing else revokes it.

// HomeOwner is an owner of a home by GitHub's ids.
type HomeOwner struct{ Org, User int64 }

// HomeKey is a key the cluster lists of a home: the compute its name says it was made for,
// and that name.
type HomeKey struct{ Compute, Entity string }

// HomeKeysJudged is what the ledger says of a home's listed keys beyond those it already owes.
type HomeKeysJudged struct {
	// Forgotten are the keys no row owes whose compute the ledger does not charge.
	Forgotten []HomeKey
	// Uncertain are those no row owes whose compute the ledger charges, and those whose row names
	// another key or a start's compute the ledger does not hold: could-not-tell, and never revoked.
	Uncertain []HomeKey
}

// HomeOwners is every owner the ledger holds that may have a home, by GitHub's ids.
func (a *Allocator) HomeOwners(ctx context.Context) ([]HomeOwner, error) {
	var out []HomeOwner

	err := a.db.View(ctx, func(tx querier) error {
		rows, err := state.ReadQueries(tx).ListHomeOwners(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the homes' owners: %w", err)
		}

		out = make([]HomeOwner, 0, len(rows))
		for i := range rows {
			out = append(out, HomeOwner{Org: rows[i].OrgID, User: rows[i].UserID})
		}

		return nil
	})

	return out, err
}

// JudgeHomeKeys says what the ledger holds of keys listed at place, and records nothing: what
// `billet check` reports. Ask it only after the listing was read.
func (a *Allocator) JudgeHomeKeys(ctx context.Context, place string, keys []HomeKey) (HomeKeysJudged, error) {
	var out HomeKeysJudged

	err := a.db.View(ctx, func(tx querier) error {
		var err error

		out, err = judgeHomeKeys(ctx, state.ReadQueries(tx), place, keys)

		return err
	})

	return out, err
}

// RecordForgottenHomeKeys records owed every key of owner's home, listed at place, that the
// ledger forgot, and answers what it judged. ONE WRITE TRANSACTION, at the controller's claim, read
// after the listing: a start's record commits before its key is made, so a key listed whose record
// is not there now is no start under way. The caller proved the home is owner's.
func (a *Allocator) RecordForgottenHomeKeys(ctx context.Context, place string, owner HomeOwner, keys []HomeKey) (
	HomeKeysJudged, error,
) {
	if strings.TrimSpace(place) == "" || owner.Org <= 0 || owner.User <= 0 {
		return HomeKeysJudged{}, fmt.Errorf("%w: a forgotten key names no place or no owner", ErrComputeHomeRefused)
	}

	var out HomeKeysJudged

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		var err error

		out, err = judgeHomeKeys(ctx, q, place, keys)
		if err != nil {
			return err
		}

		for _, k := range out.Forgotten {
			// ONE RECORDED REVOKED IS OWED AGAIN; any other has no row, and is given one. Its workspace
			// is its compute's where the ledger holds that, and otherwise none, which is what lists it for
			// revocation with no compute to prove gone.
			n, err := q.ReoweComputeHome(ctx, ledgerdb.ReoweComputeHomeParams{ComputeID: k.Compute, Place: place,
				Entity: k.Entity})
			if err != nil {
				return fmt.Errorf("alloc: owe compute %s's home key at %s again: %w", k.Compute, place, err)
			}

			if n > 0 {
				continue
			}

			c, err := readComputeTx(ctx, q, k.Compute)
			if err != nil && !errors.Is(err, ErrComputeNotFound) {
				return err
			}

			if err := q.InsertComputeHome(ctx, ledgerdb.InsertComputeHomeParams{
				ComputeID: k.Compute, Place: place, WorkspaceID: c.WorkspaceID, Backend: config.HomesCephFS,
				OwnerOrg: owner.Org, OwnerUser: owner.User, Entity: k.Entity, RecordedAt: ts(a.now()),
			}); err != nil {
				return fmt.Errorf("alloc: record compute %s's forgotten home key at %s: %w", k.Compute, place, err)
			}
		}

		return nil
	})
	if err != nil {
		return HomeKeysJudged{}, err
	}

	return out, nil
}

func judgeHomeKeys(ctx context.Context, q state.ReadOps, place string, keys []HomeKey) (HomeKeysJudged, error) {
	var out HomeKeysJudged

	for _, k := range keys {
		if k.Compute == "" || k.Entity == "" {
			return HomeKeysJudged{}, fmt.Errorf("%w: a listed key names no compute", ErrComputeHomeRefused)
		}

		rows, err := q.ListComputeHomes(ctx, k.Compute)
		if err != nil {
			return HomeKeysJudged{}, fmt.Errorf("alloc: read compute %s's homes: %w", k.Compute, err)
		}

		// started is a row a start wrote, which names its workspace.
		var owed, other, started bool

		for i := range rows {
			if r := &rows[i]; r.Place == place {
				other = r.Entity != k.Entity
				owed = !other && r.State == "owed"
				started = r.WorkspaceID != ""
			}
		}

		c, err := readComputeTx(ctx, q, k.Compute)
		if err != nil && !errors.Is(err, ErrComputeNotFound) {
			return HomeKeysJudged{}, err
		}

		switch {
		case owed && (err == nil || !started):
		// CHARGED, SO IT MAY BE RUNNING WITH THIS KEY: never revoked on the ledger's silence. And a start's
		// own row whose compute the ledger does not hold is a ledger that contradicts itself, whose
		// debt nothing could prove settled.
		case other, err == nil && c.Phase.Charged(), err != nil && started:
			out.Uncertain = append(out.Uncertain, k)
		default:
			out.Forgotten = append(out.Forgotten, k)
		}
	}

	return out, nil
}
