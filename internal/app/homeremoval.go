package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// ErrHomeRemovalUnavailable is a deployment whose homes cannot be removed as things stand: a
// CephFS identity without `fs subvolume rm`, or no homes at all. No record is opened for it.
var ErrHomeRemovalUnavailable = errors.New("app: this deployment's homes cannot be removed")

// ErrHomeGoneUnrecorded is a home proved gone whose removal's record could not be written
// done: a run that finds it open resumes it, finds the home gone and records it.
var ErrHomeGoneUnrecorded = errors.New("app: the home is proved gone, and its removal could not be recorded done")

// homeRemoverClient is what a removal asks of the CephFS cluster: internal/store/ceph's
// Homes, or a test's.
type homeRemoverClient interface {
	RemovalAvailable(ctx context.Context) error
	Remove(ctx context.Context, owner agentauth.Owner) error
	// Where is the cluster, volume and group a home is reached at, which a removal is
	// admitted and proved at.
	Where(ctx context.Context) (string, error)
}

// homeRemovalLedger is what a removal asks of the ledger: the allocator, or a test's.
type homeRemovalLedger interface {
	BeginHomeRemoval(ctx context.Context, org, user int64, backend, place, by string) (alloc.HomeRemoval, error)
	OpenHomeRemoval(ctx context.Context, org, user int64) (alloc.HomeRemoval, bool, error)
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
// AN UNAVAILABLE REMOVAL OPENS NOTHING: a CephFS identity without the cap.
//
// AN EFS HOME'S REMOVAL IS ADMITTED HERE AND CARRIED OUT BY THE CONTROLLER (workspacectl's
// removeHomes), since the home is reached only through its owner's own access point, from a
// node in the file system's network: the removal is answered open, and done once the
// controller proved it (WaitHomeRemoval).
func RemoveHome(ctx context.Context, cfg *config.Config, a *alloc.Allocator, org, user int64, by string,
) (alloc.HomeRemoval, error) {
	switch cfg.HomesBackend() {
	case config.HomesCephFS:
	case config.HomesEFS:
		efs := cfg.Server.Workspaces.Homes.EFS

		return a.BeginHomeRemoval(ctx, org, user, config.HomesEFS, config.EFSHomesPlace(efs.Region,
			efs.FileSystemID), by)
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
		// AN OPEN REMOVAL IS NAMED, since starts wait on it while it stays open.
		open, found, openErr := a.OpenHomeRemoval(ctx, org, user)
		if openErr == nil && found {
			err = fmt.Errorf("removal %s is open and waits for this: %w", open.ID, err)
		}

		if errors.Is(err, ceph.ErrRemovalUnavailable) {
			return open, fmt.Errorf("%w: %w", ErrHomeRemovalUnavailable, err)
		}

		return open, err
	}

	place, err := homes.Where(ctx)
	if err != nil {
		return alloc.HomeRemoval{}, fmt.Errorf("where the home is reached could not be told: %w", err)
	}

	removal, err := a.BeginHomeRemoval(ctx, org, user, config.HomesCephFS, place, by)
	if err != nil {
		return alloc.HomeRemoval{}, err
	}

	err = homes.Remove(ctx, agentauth.Owner{Org: org, User: user})

	// THE PROOF IS THE PLACE'S IT WAS ADMITTED AT: a cluster this control plane reached
	// another way while it removed proves nothing of the home there.
	if err == nil {
		if now, whereErr := homes.Where(ctx); whereErr != nil || now != removal.Place {
			err = fmt.Errorf("the home is reached at %q now, and its removal was admitted at %s: %w", now,
				removal.Place, whereErr)
		}
	}

	if err != nil {
		// THE REMOVAL STAYS OPEN, saying what could not be told, and a start still waits.
		note := "the home's removal could not be proved: " + err.Error()
		if noteErr := a.NoteHomeRemoval(ctx, removal.ID, note); noteErr != nil {
			return removal, errors.Join(err, noteErr)
		}

		removal.Detail = note

		return removal, err
	}

	const done = "the home's subvolume is removed, which the cluster purges, and no longer read; every key to it " +
		"was revoked before"
	if err := a.FinishHomeRemoval(ctx, removal.ID, done); err != nil {
		return removal, fmt.Errorf("%w: %w", ErrHomeGoneUnrecorded, err)
	}

	removal.Open, removal.Detail = false, done

	return removal, nil
}

// homeRemovalPoll is how often WaitHomeRemoval reads a removal the controller carries out.
const homeRemovalPoll = 5 * time.Second

// WaitHomeRemoval reads removal id of the owner org/user until the controller proved it done, an
// operator abandoned it, or ctx ends, and answers it as last read: an EFS home's removal, which
// the controller carries out (#1465). One still open at ctx's end is answered open, with what its
// last step could not tell.
func WaitHomeRemoval(ctx context.Context, a *alloc.Allocator, org, user int64, id string) (alloc.HomeRemoval, error) {
	t := time.NewTicker(homeRemovalPoll)
	defer t.Stop()

	for {
		all, err := a.HomeRemovals(context.WithoutCancel(ctx), org, user, 100)
		if err != nil {
			return alloc.HomeRemoval{}, err
		}

		var now alloc.HomeRemoval

		for _, r := range all {
			if r.ID == id {
				now = r
			}
		}

		if now.ID == "" {
			return alloc.HomeRemoval{}, fmt.Errorf("removal %s is not recorded for owner %d/%d", id, org, user)
		}

		if !now.Open {
			return now, nil
		}

		select {
		case <-ctx.Done():
			return now, nil
		case <-t.C:
		}
	}
}
