package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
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
	BeginHomeRemoval(ctx context.Context, org, user int64, backend, place, target, by string) (alloc.HomeRemoval,
		error)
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
		deployment, err := state.DeploymentID(cfg.Server.IdentityDir)
		if err != nil {
			return alloc.HomeRemoval{}, err
		}

		homes, err := NewEFSHomes(*cfg.Server.Workspaces.Homes.EFS, deployment, a)
		if err != nil {
			return alloc.HomeRemoval{}, err
		}

		return removeEFSHome(ctx, a, homes, org, user, by)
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

	removal, err := a.BeginHomeRemoval(ctx, org, user, config.HomesCephFS, place, "", by)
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

		for i := range all {
			if all[i].ID == id {
				now = all[i]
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

// efsRemovalLedger is what an EFS home's admission asks of the ledger: the allocator, or a test's.
type efsRemovalLedger interface {
	homeRemovalLedger
	WorkspaceNodes(ctx context.Context) ([]alloc.WorkspaceNode, error)
	EFSHomeProbes(ctx context.Context) ([]alloc.EFSHomeProbe, error)
}

// efsRemovalTargets is what an EFS home's admission asks of the homes: EFSHomes, or a test's.
type efsRemovalTargets interface {
	RemovalTarget(ctx context.Context, owner agentauth.Owner) (string, error)
	Where() string
	FileSystem() string
	AuthorizeRemoval(ctx context.Context, target, removal string) error
}

// efsRemovalRevoker is what an EFS removal's abandon takes its authority off its access point through:
// EFSHomes, or a test's.
type efsRemovalRevoker interface {
	Where() string
	RevokeRemoval(ctx context.Context, target, removal string) error
}

// homeAbandonLedger is what an abandon reads and writes: the allocator, or a test's.
type homeAbandonLedger interface {
	OpenHomeRemovals(ctx context.Context, backend string, limit int) ([]alloc.HomeRemoval, error)
	AbandonHomeRemoval(ctx context.Context, id, by string) error
}

// AbandonHomeRemoval is `billet workspaces homes abandon`: an operator gives up open removal id, asked
// by by. An EFS removal's authority is taken off its access point first (#1465), where this control
// plane reaches the file system it was admitted at, once no dispatch of it may still run: the
// controller carries out nothing its access point does not authorize, so a row restored from before
// this abandon does nothing. Then the row is abandoned, refused again by the ledger while a dispatch
// may still run. ErrRemovalTagLeft says the row was abandoned where its access point could not be
// reached, so its tag stays on it.
func AbandonHomeRemoval(ctx context.Context, cfg *config.Config, a *alloc.Allocator, id, by string) error {
	var homes efsRemovalRevoker

	if cfg.HomesBackend() == config.HomesEFS {
		deployment, err := state.DeploymentID(cfg.Server.IdentityDir)
		if err != nil {
			return err
		}

		h, err := NewEFSHomes(*cfg.Server.Workspaces.Homes.EFS, deployment, a)
		if err != nil {
			return err
		}

		homes = h
	}

	return abandonHomeRemoval(ctx, a, homes, id, by, time.Now())
}

// ErrRemovalTagLeft is an EFS removal abandoned while this control plane reaches no access point of
// its file system, so the removal's tag is left on its access point, to be taken off by hand.
var ErrRemovalTagLeft = errors.New("the removal is abandoned, and its tag is left on its access point, whose " +
	"file system this control plane does not reach; take it off by hand")

// abandonHomeRemoval is AbandonHomeRemoval over a ledger and homes a test replaces; homes is nil where
// the deployment's homes are not EFS.
func abandonHomeRemoval(ctx context.Context, a homeAbandonLedger, homes efsRemovalRevoker, id, by string,
	now time.Time,
) error {
	open, err := a.OpenHomeRemovals(ctx, config.HomesEFS, 1000)
	if err != nil {
		return err
	}

	var r *alloc.HomeRemoval

	for i := range open {
		if open[i].ID == id {
			r = &open[i]
		}
	}

	if r == nil || r.Target == "" {
		return a.AbandonHomeRemoval(ctx, id, by)
	}

	// NOT WHILE A DISPATCH OR A DELETE MAY STILL RUN: its fence first, then the tag, then the row, which
	// the ledger refuses again on the same fence.
	if until, err := time.Parse(time.RFC3339Nano, r.AttemptedUntil); err == nil && until.After(now) {
		return fmt.Errorf("%w: removal %s may still be running on a node or deleting its access point until %s; "+
			"abandon it after", alloc.ErrHomeRemovalRefused, id, r.AttemptedUntil)
	}

	tagLeft := homes == nil || homes.Where() != r.Place

	if !tagLeft {
		if err := homes.RevokeRemoval(ctx, r.Target, r.ID); err != nil {
			return fmt.Errorf("removal %s's authority could not be taken off access point %s, so it is not "+
				"abandoned: %w", id, r.Target, err)
		}
	}

	if err := a.AbandonHomeRemoval(ctx, id, by); err != nil {
		return err
	}

	if tagLeft {
		return fmt.Errorf("%w: removal %s, access point %s at %s", ErrRemovalTagLeft, id, r.Target, r.Place)
	}

	return nil
}

// removeEFSHome admits the removal of owner org/user's EFS home, bound to the access point the
// file system holds for them (#1465). AN UNAVAILABLE REMOVAL OPENS NOTHING: one no node can carry
// out (none at the emptying's wire has proved it reaches this file system) would hold the owner's
// starts for nothing, and one whose access point could not be found or told apart is refused. An
// owner the ledger and the file system hold nothing for has nothing to remove, and the removal is
// recorded done in the transaction that admits it (alloc.BeginHomeRemoval), saying so.
func removeEFSHome(ctx context.Context, a efsRemovalLedger, homes efsRemovalTargets, org, user int64, by string,
) (alloc.HomeRemoval, error) {
	if err := efsRemovalAvailable(ctx, a, homes.FileSystem(), time.Now()); err != nil {
		return alloc.HomeRemoval{}, err
	}

	target, err := homes.RemovalTarget(ctx, agentauth.Owner{Org: org, User: user})
	if err != nil {
		return alloc.HomeRemoval{}, fmt.Errorf("the owner's access point could not be found: %w", err)
	}

	r, err := a.BeginHomeRemoval(ctx, org, user, config.HomesEFS, homes.Where(), target, by)
	if err != nil || !r.Open {
		return r, err
	}

	// THE OPERATOR'S AUTHORITY, ON THE ACCESS POINT ITSELF (#1465): what the controller requires before it
	// acts, and an abandon takes off first, so a row whose authority ended carries none. A resume tags
	// again: running the command is the operator's intent, given again.
	if err := homes.AuthorizeRemoval(ctx, r.Target, r.ID); err != nil {
		return r, fmt.Errorf("removal %s is admitted, and its access point is not yet tagged with it, so the "+
			"controller does nothing of it; run the command again: %w", r.ID, err)
	}

	return r, nil
}

// efsRemovalAvailable is nil once a node at the emptying's wire has proved it reaches fileSystem: its
// current process's last probe, fresh, reaching a mount target (JudgeEFSTunnel, billet check's rule).
func efsRemovalAvailable(ctx context.Context, a efsRemovalLedger, fileSystem string, now time.Time) error {
	nodes, err := a.WorkspaceNodes(ctx)
	if err != nil {
		return err
	}

	probes, err := a.EFSHomeProbes(ctx)
	if err != nil {
		return err
	}

	byNode := map[string]alloc.EFSHomeProbe{}
	for i := range probes {
		byNode[probes[i].Node] = probes[i]
	}

	for i := range nodes {
		p, answered := byNode[nodes[i].Name]

		if v := JudgeEFSTunnel(nodes[i], p, answered, fileSystem, now); nodes[i].Wire >= nodeapi.VersionHomeEmpty &&
			v.Unchecked == "" && len(v.Reached) > 0 {
			return nil
		}
	}

	return fmt.Errorf("%w: no node at wire %d has lately proved it reaches %s, and only one can empty a home "+
		"there; upgrade a node that attaches EFS homes, or see billet check's homes check",
		ErrHomeRemovalUnavailable, nodeapi.VersionHomeEmpty, fileSystem)
}
