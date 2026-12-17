package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/efshome"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/workspacectl"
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
	AuthorizeHomeRemoval(ctx context.Context, id, target, authority string, until time.Time, reset bool) error
}

// The bounds of an operator's tag of a removal's access point with its authority, and an abandon's
// untag of it (#1465). removalTagBound is the absolute deadline of a tag's call and its read back,
// retries included, and removalTagFence how long the removal's window is extended, from the same
// instant, before it is sent, past that deadline: an abandon waits it out, so no tag in flight lands
// after. removalUntagBound is the deadline of an abandon's untag and its read back, and
// removalRevokeTurn the turn its reservation holds, past that deadline, which another abandon and a
// new removal of the same owner wait out, so no untag in flight takes a later tag off.
const (
	removalTagBound   = 60 * time.Second
	removalTagFence   = 2 * time.Minute
	removalUntagBound = 45 * time.Second
	removalRevokeTurn = time.Minute
)

// efsRemovalTargets is what an EFS home's admission asks of the homes: EFSHomes, or a test's.
type efsRemovalTargets interface {
	RemovalTarget(ctx context.Context, owner agentauth.Owner) (string, error)
	Where() string
	FileSystem() string
	RemovalAuthority(ctx context.Context, target, removal string) (workspacectl.RemovalAuthority, string, error)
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
	HomeRemoval(ctx context.Context, id string) (alloc.HomeRemoval, bool, error)
	ReserveHomeRemovalAbandon(ctx context.Context, id string, turn time.Duration) error
	AbandonHomeRemoval(ctx context.Context, id, by string) error
}

// AbandonHomeRemoval is `billet workspaces homes abandon`: an operator gives up open removal id, asked
// by by. An EFS removal is reserved for its abandonment first (#1465), after which no step of it is
// claimed, and once its fence has run out its authority comes off its access point, read back, and
// only then is it abandoned, refused again by the ledger on the same fence: the controller carries out
// nothing its access point does not authorize, so a row restored from before this abandon does
// nothing. Where this control plane no longer reaches the file system the removal was admitted at, its
// operator takes the tag off by hand and says so (untaggedByHand); otherwise it is refused.
func AbandonHomeRemoval(ctx context.Context, cfg *config.Config, a *alloc.Allocator, id, by string,
	untaggedByHand bool,
) error {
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

	return abandonHomeRemoval(ctx, a, homes, id, by, untaggedByHand, time.Now())
}

// ErrRemovalTagLeft is an EFS removal's abandon refused while this control plane reaches no access
// point of its file system: its operator takes the removal's tag off by hand, and says so.
var ErrRemovalTagLeft = errors.New("the removal's authority is on an access point this control plane " +
	"does not reach")

// abandonHomeRemoval is AbandonHomeRemoval over a ledger and homes a test replaces; homes is nil where
// abandonHomeRemoval is AbandonHomeRemoval over a ledger and homes a test replaces; homes is nil where
// the deployment's homes are not EFS.
func abandonHomeRemoval(ctx context.Context, a homeAbandonLedger, homes efsRemovalRevoker, id, by string,
	untaggedByHand bool, now time.Time,
) error {
	r, found, err := a.HomeRemoval(ctx, id)

	switch {
	case err != nil:
		return err
	case !found:
		return fmt.Errorf("%w: home removal %s is not recorded", alloc.ErrHomeRemovalRefused, id)
	case !r.Open:
		return fmt.Errorf("%w: home removal %s is not open", alloc.ErrHomeRemovalRefused, id)
	case r.Backend != config.HomesEFS || r.Target == "":
		return a.AbandonHomeRemoval(ctx, id, by)
	}

	// RESERVED FIRST, AND THIS ABANDON'S TURN AT THE TAG TAKEN: from now nothing of it is claimed, and no
	// other abandon, nor a new removal of the owner's, acts until the turn runs out.
	if err := a.ReserveHomeRemovalAbandon(ctx, id, removalRevokeTurn); err != nil {
		return err
	}

	// AS IT STANDS ONCE RESERVED, which nothing extends from here: the reservation's drain and the window
	// each a step claimed before it set, the latter read strictly.
	if r, _, err = a.HomeRemoval(ctx, id); err != nil {
		return err
	}

	reservedAt, err := time.Parse(time.RFC3339Nano, r.RevokingAt)
	if err != nil {
		return fmt.Errorf("removal %s's reservation %q does not read: %w", id, r.RevokingAt, err)
	}

	waitUntil := reservedAt.Add(alloc.HomeRemovalDrain)

	if r.AttemptedUntil != "" {
		until, err := time.Parse(time.RFC3339Nano, r.AttemptedUntil)
		if err != nil {
			return fmt.Errorf("removal %s's window %q does not read, so whether a step of it still runs cannot be "+
				"told: %w", id, r.AttemptedUntil, err)
		}

		if until.After(waitUntil) {
			waitUntil = until
		}
	}

	if waitUntil.After(now) {
		return fmt.Errorf("%w: removal %s is reserved for its abandonment, and a step begun before may still run "+
			"until %s; run this again after", alloc.ErrHomeRemovalRefused, id, waitUntil.UTC().Format(time.RFC3339))
	}

	switch {
	case homes != nil && homes.Where() == r.Place:
		// A WALL-CLOCK BOUND, short of this abandon's turn, which another abandon and a new removal wait out.
		untagCtx, cancel := context.WithTimeout(ctx, removalUntagBound)
		defer cancel()

		if err := homes.RevokeRemoval(untagCtx, r.Target, r.ID); err != nil {
			return fmt.Errorf("removal %s's authority could not be taken off access point %s, so it is not "+
				"abandoned: %w", id, r.Target, err)
		}
	case !untaggedByHand:
		return fmt.Errorf("%w: removal %s's authority is on access point %s at %s, which this control plane no "+
			"longer reaches; take it off by hand (aws efs untag-resource --resource-id %s --tag-keys %s) and run "+
			"this again with --untagged-by-hand", ErrRemovalTagLeft, id, r.Target, r.Place, r.Target,
			efshome.TagRemoval)
	}

	return a.AbandonHomeRemoval(ctx, id, by)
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

	return r, authorizeRemoval(ctx, a, homes, r, time.Now)
}

// authorizeRemoval tags r's access point with its authority (#1465): what the controller requires
// before it acts, and an abandon takes off first, so a row whose authority ended carries none. A
// resume tags again, running the command being the operator's intent, given again. A removal whose
// access point carries its current authority keeps it and its phase; one whose authority lapsed (its
// tag gone, or another), positively read so, is authorized afresh, a new authority from the admitted
// phase, so no emptying proved under the lapsed one is ever acted on. One that could not be read, or
// whose access point is gone, is left as it is.
//
// THE TAG'S DEADLINE AND ITS WINDOW FROM ONE INSTANT, taken once the access point was read: the window
// is recorded, refused for a removal reserved for its abandonment, past the deadline, and the tag is
// sent and retried only before it, so no tag lands after an abandon waited the window out.
func authorizeRemoval(ctx context.Context, a efsRemovalLedger, homes efsRemovalTargets, r alloc.HomeRemoval,
	now func() time.Time,
) error {
	auth, _, err := homes.RemovalAuthority(ctx, r.Target, r.AuthorityTag())

	switch {
	case err != nil:
		return fmt.Errorf("removal %s is admitted, and whether its access point %s carries its authority could not "+
			"be told, so nothing is changed; run the command again: %w", r.ID, r.Target, err)
	case auth == workspacectl.AuthorityGone:
		return fmt.Errorf("removal %s is admitted, and its access point %s is gone, so nothing is tagged; the "+
			"controller finishes it or says what it cannot tell", r.ID, r.Target)
	}

	authority, reset := r.Authority, auth != workspacectl.AuthorityHeld
	if reset {
		if authority, err = newRemovalAuthority(); err != nil {
			return err
		}
	}

	at := now()
	tagCtx, cancel := context.WithDeadline(ctx, at.Add(removalTagBound))
	defer cancel()

	if err := a.AuthorizeHomeRemoval(ctx, r.ID, r.Target, authority, at.Add(removalTagFence), reset); err != nil {
		return fmt.Errorf("removal %s is not authorized on its access point, being abandoned or no longer open: %w",
			r.ID, err)
	}

	r.Authority = authority

	if err := homes.AuthorizeRemoval(tagCtx, r.Target, r.AuthorityTag()); err != nil {
		return fmt.Errorf("removal %s is admitted, and whether its access point %s carries its authority could not "+
			"be told, so it may or may not be carried out; run the command again: %w", r.ID, r.Target, err)
	}

	return nil
}

// newRemovalAuthority is a fresh authorization's value: 128 random bits, in hex.
func newRemovalAuthority() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("make a removal's authority: %w", err)
	}

	return hex.EncodeToString(b), nil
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
