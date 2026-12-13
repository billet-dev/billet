package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// ErrHomeRemovalUnavailable is a deployment whose homes cannot be removed as things stand:
// a CephFS identity without `fs subvolume rm`, or EFS, whose removal is not built yet. No
// record is opened for it.
var ErrHomeRemovalUnavailable = errors.New("app: this deployment's homes cannot be removed")

// homeRemoverClient is what a removal asks of the CephFS cluster: internal/store/ceph's
// Homes, or a test's.
type homeRemoverClient interface {
	RemovalAvailable(ctx context.Context) error
	Remove(ctx context.Context, owner agentauth.Owner) error
}

// homeRemovalLedger is what a removal asks of the ledger: the allocator, or a test's.
type homeRemovalLedger interface {
	BeginHomeRemoval(ctx context.Context, org, user int64, backend, by string) (alloc.HomeRemoval, error)
	FinishHomeRemoval(ctx context.Context, id, detail string) error
	NoteHomeRemoval(ctx context.Context, id, detail string) error
}

// RemoveHome removes the credential home of the owner GitHub names org and user (#1465),
// for an operator offboarding them: by is who asked, recorded with the removal.
//
// THE LEDGER FIRST, THE BACKEND AFTER, AND DONE ONLY ON PROOF. The removal is admitted in
// the transaction that refuses it while the owner has a workspace that is not destroyed or a
// compute key to the home still owed (alloc.BeginHomeRemoval), and a start that would give
// the owner a home waits while it is open. It is recorded done only once the backend proves
// the home gone; anything else leaves it open, with what could not be told, for the next run
// to resume.
//
// AN UNAVAILABLE REMOVAL OPENS NOTHING: a CephFS identity without the cap, and EFS, whose
// removal through the owner's own access point is #1465's second part.
func RemoveHome(ctx context.Context, cfg *config.Config, a *alloc.Allocator, org, user int64, by string,
) (alloc.HomeRemoval, error) {
	switch cfg.HomesBackend() {
	case config.HomesCephFS:
	case config.HomesEFS:
		return alloc.HomeRemoval{}, fmt.Errorf("%w: removing an EFS home through its owner's own access point is "+
			"not built yet (#1465)", ErrHomeRemovalUnavailable)
	default:
		return alloc.HomeRemoval{}, fmt.Errorf("%w: server.workspaces.homes names no backend, so no home was made",
			ErrHomeRemovalUnavailable)
	}

	deployment, err := state.DeploymentID(cfg.Server.IdentityDir)
	if err != nil {
		return alloc.HomeRemoval{}, err
	}

	homes, err := NewCephFSHomes(*cfg.Server.Workspaces.Homes.CephFS, deployment)
	if err != nil {
		return alloc.HomeRemoval{}, err
	}
	defer homes.Close()

	remover, ok := homes.homes.(homeRemoverClient)
	if !ok {
		return alloc.HomeRemoval{}, fmt.Errorf("%w: the homes client removes nothing", ErrHomeRemovalUnavailable)
	}

	return removeHome(ctx, a, remover, org, user, by)
}

// removeHome is RemoveHome over a ledger and a cluster a test replaces.
func removeHome(ctx context.Context, a homeRemovalLedger, homes homeRemoverClient, org, user int64, by string,
) (alloc.HomeRemoval, error) {
	if err := homes.RemovalAvailable(ctx); err != nil {
		if errors.Is(err, ceph.ErrRemovalUnavailable) {
			return alloc.HomeRemoval{}, fmt.Errorf("%w: %w", ErrHomeRemovalUnavailable, err)
		}

		return alloc.HomeRemoval{}, err
	}

	removal, err := a.BeginHomeRemoval(ctx, org, user, config.HomesCephFS, by)
	if err != nil {
		return alloc.HomeRemoval{}, err
	}

	if err := homes.Remove(ctx, agentauth.Owner{Org: org, User: user}); err != nil {
		// THE REMOVAL STAYS OPEN, saying what could not be told, and a start still waits.
		note := "the home's removal could not be proved: " + err.Error()
		if noteErr := a.NoteHomeRemoval(ctx, removal.ID, note); noteErr != nil {
			return removal, errors.Join(err, noteErr)
		}

		removal.Detail = note

		return removal, err
	}

	const done = "the home's subvolume is gone, with its files; every key to it was revoked before it was removed"
	if err := a.FinishHomeRemoval(ctx, removal.ID, done); err != nil {
		return removal, fmt.Errorf("the home is gone, and its removal could not be recorded done; run it again: %w",
			err)
	}

	removal.Open, removal.Detail = false, done

	return removal, nil
}
