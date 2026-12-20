package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// RecordLeaseGitHubTarget records the GitHub owner a lease's runner is about to
// be registered on, by its path (`owner` or `owner/name`).
//
// BEFORE THE REGISTRATION IS MINTED, by the caller: a mint whose answer is lost
// leaves a runner on GitHub and no binding naming it, and its recovery has only
// this to find the owner by. Fenced on the epoch and written once: the same
// path again is a retry, and another is ErrConflict, because a lease's runner is
// registered on one owner and a second answer would send its removal elsewhere.
func (a *Allocator) RecordLeaseGitHubTarget(ctx context.Context, leaseID string, epoch int64, path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("alloc: a lease's GitHub target must not be empty")
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := a.load(ctx, tx, leaseID, epoch); err != nil {
			return err
		}

		q := state.WriteQueries(tx)

		recorded, err := q.ReadLeaseGitHubTarget(ctx, leaseID)
		if err != nil {
			return fmt.Errorf("alloc: read the GitHub target of lease %s: %w", leaseID, err)
		}

		// GITHUB'S OWNER NAMES ARE CASE-INSENSITIVE: another spelling of the
		// recorded owner is a retry, not a second owner.
		switch {
		case strings.EqualFold(recorded, path):
			return nil
		case recorded == "":
		default:
			return fmt.Errorf("%w: lease %s's runner is registered on GitHub target %q, not %q",
				ErrConflict, leaseID, recorded, path)
		}

		if err := q.RecordLeaseGitHubTarget(ctx, ledgerdb.RecordLeaseGitHubTargetParams{
			GithubTarget: path,
			ID:           leaseID,
			Epoch:        epoch,
		}); err != nil {
			return fmt.Errorf("alloc: record the GitHub target of lease %s: %w", leaseID, err)
		}

		return nil
	})
}

// RecordLeaseScaleSet records the scale set a lease's runner is about to be registered to, by
// GitHub's id, which the caller has proved is its tier's and mints under (#1198).
//
// Fenced on the epoch and written once, as the owner is: the same set again is a retry, and
// another is ErrConflict, because a lease's runner is registered to one set. What covers a
// scale set's kept assignments is counted from it.
func (a *Allocator) RecordLeaseScaleSet(ctx context.Context, leaseID string, epoch, scaleSetID int64) error {
	if scaleSetID <= 0 {
		return errors.New("alloc: a lease's scale set must be GitHub's id for it")
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := a.load(ctx, tx, leaseID, epoch); err != nil {
			return err
		}

		q := state.WriteQueries(tx)

		recorded, err := q.ReadLeaseScaleSet(ctx, leaseID)
		if err != nil {
			return fmt.Errorf("alloc: read the scale set of lease %s: %w", leaseID, err)
		}

		switch recorded {
		case scaleSetID:
			return nil
		case 0:
		default:
			return fmt.Errorf("%w: lease %s's runner is registered to scale set %d, not %d",
				ErrConflict, leaseID, recorded, scaleSetID)
		}

		if err := q.RecordLeaseScaleSet(ctx, ledgerdb.RecordLeaseScaleSetParams{
			ScaleSetID: scaleSetID,
			ID:         leaseID,
			Epoch:      epoch,
		}); err != nil {
			return fmt.Errorf("alloc: record the scale set of lease %s: %w", leaseID, err)
		}

		return nil
	})
}

// LeaseRegistration is where a lease's runner was registered, as the node plane recorded it
// before the mint. Zero fields are not recorded.
type LeaseRegistration struct {
	ScaleSetID int64
	Owner      string
}

// LeaseRegistration reports where a lease's runner was registered, whatever phase the lease is
// in; a lease the ledger has no row for is ErrLeaseNotFound.
func (a *Allocator) LeaseRegistration(ctx context.Context, leaseID string) (LeaseRegistration, error) {
	var reg LeaseRegistration

	err := a.db.View(ctx, func(q querier) error {
		row, err := state.ReadQueries(q).ReadLeaseRegistration(ctx, leaseID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrLeaseNotFound, leaseID)
		}
		if err != nil {
			return fmt.Errorf("alloc: read where lease %s's runner was registered: %w", leaseID, err)
		}

		reg = LeaseRegistration{ScaleSetID: row.ScaleSetID, Owner: row.GithubTarget}

		return nil
	})

	return reg, err
}

// LeaseGitHubTarget reports the GitHub owner a lease's runner was registered
// on, whatever phase the lease is in. Empty when none was recorded; a lease the
// ledger has no row for is ErrLeaseNotFound.
func (a *Allocator) LeaseGitHubTarget(ctx context.Context, leaseID string) (string, error) {
	var path string

	err := a.db.View(ctx, func(q querier) error {
		var err error

		path, err = state.ReadQueries(q).ReadLeaseGitHubTarget(ctx, leaseID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrLeaseNotFound, leaseID)
		}
		if err != nil {
			return fmt.Errorf("alloc: read the GitHub target of lease %s: %w", leaseID, err)
		}

		return nil
	})

	return path, err
}
