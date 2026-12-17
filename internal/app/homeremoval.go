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
// AN EFS HOME'S REMOVAL IS CARRIED OUT HERE TOO, by this command and nothing else: the home is
// reached only through its owner's own access point, from a node in the file system's network,
// which this host's control plane asks for it (EmptyHomeThrough).
func RemoveHome(ctx context.Context, cfg *config.Config, a *alloc.Allocator, org, user int64, by string,
) (alloc.HomeRemoval, error) {
	switch cfg.HomesBackend() {
	case config.HomesCephFS:
	case config.HomesEFS:
		return removeEFSHomeOf(ctx, cfg, a, org, user, by)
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

// RemovalAuthority is what a removal's access point says of a run's authority (#1465). The zero value,
// authorityUnknown, refuses.
type RemovalAuthority int

const (
	// authorityUnknown is an access point that could not be read: nothing is done.
	authorityUnknown RemovalAuthority = iota
	// authorityHeld is an access point tagged with the run's own authority.
	authorityHeld
	// authorityMissing is an access point carrying no removal's tag.
	authorityMissing
	// authorityOther is an access point tagged with anything else.
	authorityOther
	// authorityGone is an access point EFS answers is gone, by its id.
	authorityGone
)

// efsRemovalLedger is what an EFS home's removal asks of the ledger: the allocator, or a test's.
type efsRemovalLedger interface {
	homeRemovalLedger
	WorkspaceNodes(ctx context.Context) ([]alloc.WorkspaceNode, error)
	EFSHomeProbes(ctx context.Context) ([]alloc.EFSHomeProbe, error)
	HomeRemoval(ctx context.Context, id string) (alloc.HomeRemoval, bool, error)
	ClaimHomeRemovalRun(ctx context.Context, id, target string, until time.Time) error
	AttemptHomeRemoval(ctx context.Context, id, phase, target string, until time.Time) error
	MarkHomeRemovalEmptied(ctx context.Context, id, target, detail string) error
	ClaimHomeRemovalDeleting(ctx context.Context, id, target string, until time.Time) error
}

// efsRemovalHomes is what an EFS home's removal asks of the homes: EFSHomes, or a test's.
type efsRemovalHomes interface {
	RemovalTarget(ctx context.Context, owner agentauth.Owner) (string, error)
	Where() string
	FileSystem() string
	RemovalAuthority(ctx context.Context, target, authority string) (RemovalAuthority, string, error)
	AuthorizeRemoval(ctx context.Context, target, authority string) error
	RemovalHome(ctx context.Context, owner agentauth.Owner, removal, target string) (nodeapi.HomeDelivery, bool,
		error)
	DeleteHome(ctx context.Context, target string) (bool, error)
}

// homeEmptier asks a node, through this host's control plane, to empty a home: EmptyHomeThrough, or a
// test's.
type homeEmptier func(ctx context.Context, ask HomeEmptyAsk) (HomeEmptyReply, error)

// The bounds of a run of an EFS home's removal (#1465), each from the instant its step is claimed:
// removalStepFence is how long the step is recorded to run, which another run and an abandon wait out;
// removalStepBound the deadline of everything the step sends, well inside its fence; removalTagBound
// the deadline of a tag's call and its read back; homeEmptyWindow what a node's emptying is given,
// ended on the node by its NotAfter, well inside the step's bound; removalUntagBound the bound of an
// abandon's untag and its read back; maxRemovalSteps how many steps one run takes before it says to
// run it again; and removalGoneWait how long a delete EFS took is waited for between reads.
const (
	removalStepFence  = 2 * time.Minute
	removalStepBound  = 105 * time.Second
	removalTagBound   = 60 * time.Second
	homeEmptyWindow   = 60 * time.Second
	removalUntagBound = 45 * time.Second
	maxRemovalSteps   = 30
	removalGoneWait   = 5 * time.Second
)

// efsRemoval is what a run of an EFS home's removal works through: the ledger, the homes, the control
// plane's emptying, the clock steps are recorded on and a wait.
type efsRemoval struct {
	ledger efsRemovalLedger
	homes  efsRemovalHomes
	empty  homeEmptier
	now    func() time.Time
	sleep  func(ctx context.Context, d time.Duration) error
}

// removeEFSHomeOf is RemoveHome for EFS homes, which its operator's command carries out itself (#1465).
func removeEFSHomeOf(ctx context.Context, cfg *config.Config, a *alloc.Allocator, org, user int64, by string,
) (alloc.HomeRemoval, error) {
	deployment, err := state.DeploymentID(cfg.Server.IdentityDir)
	if err != nil {
		return alloc.HomeRemoval{}, err
	}

	homes, err := NewEFSHomes(*cfg.Server.Workspaces.Homes.EFS, deployment, a)
	if err != nil {
		return alloc.HomeRemoval{}, err
	}

	empty := func(ctx context.Context, ask HomeEmptyAsk) (HomeEmptyReply, error) {
		return EmptyHomeThrough(ctx, cfg, ask)
	}

	return efsRemoval{ledger: a, homes: homes, empty: empty, now: time.Now, sleep: sleepCtx}.remove(ctx, org,
		user, by)
}

// remove admits the removal of owner org/user's EFS home, bound to the access point the file system
// holds for them, or resumes the one open, and carries it out in this run (#1465). Nothing else carries
// one out, so a removal a ledger restore put back does nothing until an operator runs this again.
//
// AN UNAVAILABLE REMOVAL OPENS NOTHING: one no node can carry out (none at the emptying's wire has
// proved it reaches this file system) would hold the owner's starts for nothing, and one whose access
// point could not be found or told apart is refused. An owner the ledger and the file system hold
// nothing for has nothing to remove, and the removal is recorded done in the transaction that admits
// it (alloc.BeginHomeRemoval), saying so. An open removal is resumed bound to its own access point,
// whatever the file system holds now.
//
// A RUN THAT DOES NOT FINISH leaves the removal open, saying what it could not tell, and this command
// run again goes on from where it was.
func (e efsRemoval) remove(ctx context.Context, org, user int64, by string) (alloc.HomeRemoval, error) {
	open, found, err := e.ledger.OpenHomeRemoval(ctx, org, user)
	if err != nil {
		return alloc.HomeRemoval{}, err
	}

	var target string

	if found && open.Backend == config.HomesEFS && open.Place == e.homes.Where() {
		target = open.Target
	} else {
		if err := efsRemovalAvailable(ctx, e.ledger, e.homes.FileSystem(), e.now()); err != nil {
			return alloc.HomeRemoval{}, err
		}

		if target, err = e.homes.RemovalTarget(ctx, agentauth.Owner{Org: org, User: user}); err != nil {
			return alloc.HomeRemoval{}, fmt.Errorf("the owner's access point could not be found: %w", err)
		}
	}

	r, err := e.ledger.BeginHomeRemoval(ctx, org, user, config.HomesEFS, e.homes.Where(), target, by)
	if err != nil || !r.Open {
		return r, err
	}

	runErr := e.run(ctx, r)

	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	// THE REMOVAL STAYS OPEN, saying what could not be told, and a start still waits; a run refused
	// at its claim says nothing over the run that holds it.
	if runErr != nil && !errors.Is(runErr, alloc.ErrHomeRemovalRefused) {
		if noteErr := e.ledger.NoteHomeRemoval(record, r.ID, runErr.Error()); noteErr != nil {
			runErr = errors.Join(runErr, noteErr)
		}
	}

	// AS IT STANDS NOW, read again whatever the run did.
	if got, found, err := e.ledger.HomeRemoval(record, r.ID); err == nil && found {
		r = got
	}

	return r, runErr
}

// errTargetGone says a removal's access point is gone, by its id.
var errTargetGone = errors.New("the removal's access point is gone")

// run carries removal r forward until it is done, or a step could not tell, in one run of its
// operator's command:
//
//   - the run claimed while no step of another may still run, and its access point read: one gone
//     after the home was recorded emptied through it finishes the removal, one gone before it can no
//     longer be emptied, and its operator abandons it;
//   - the access point tagged with this run's own authority, billet:removal=<id>.<run>, read back;
//   - before every step, the step claimed and recorded with the window it may run in, then the tag
//     read again and required to be this run's, so another run or an abandon that took it stops this
//     one before anything more is sent;
//   - the home emptied by a node through the access point, its emptied answer this run's own, asked
//     again of the next node where one did not answer, once its window has passed;
//   - and only then the access point deleted, and proved gone by id.
func (e efsRemoval) run(ctx context.Context, r alloc.HomeRemoval) error {
	if r.Target == "" {
		return errors.New("this removal names no access point to remove")
	}

	run, err := newRemovalRun()
	if err != nil {
		return err
	}

	authority := r.ID + "." + run

	// THE RUN'S WINDOW, AND THE TAG'S DEADLINE INSIDE IT, from before the instant it is recorded.
	tagCtx, cancelTag := context.WithTimeout(ctx, removalTagBound)
	defer cancelTag()

	if err := e.ledger.ClaimHomeRemovalRun(ctx, r.ID, r.Target, e.now().Add(removalStepFence)); err != nil {
		return err
	}

	switch auth, _, err := e.homes.RemovalAuthority(tagCtx, r.Target, ""); {
	case err != nil:
		return fmt.Errorf("access point %s could not be read, so nothing is done; run the command again: %w",
			r.Target, err)
	case auth == authorityGone:
		return e.gone(ctx, r)
	}

	if err := e.homes.AuthorizeRemoval(tagCtx, r.Target, authority); err != nil {
		return fmt.Errorf("whether access point %s carries this run's authority could not be told, so nothing more "+
			"is done; run the command again: %w", r.Target, err)
	}

	cancelTag()

	emptied := false
	deleted := false
	last := ""

	var lastUntil time.Time

	for step := 0; ; step++ {
		if step >= maxRemovalSteps {
			return fmt.Errorf("the removal did not finish in %d steps; run the command again to go on", step)
		}

		current, found, err := e.ledger.HomeRemoval(ctx, r.ID)

		switch {
		case err != nil:
			return err
		case !found || !current.Open:
			return nil
		}

		if !emptied {
			// A NODE ASKED BEFORE WHICH DID NOT ANSWER MAY RUN UNTIL ITS WINDOW ENDS: none other is
			// asked to empty the same home before.
			if err := e.sleep(ctx, lastUntil.Sub(e.now())); err != nil {
				return err
			}

			done, node, until, err := e.emptyStep(ctx, current, authority, last)

			switch {
			case errors.Is(err, errTargetGone):
				return e.gone(ctx, current)
			case err != nil:
				return err
			case !done:
				if node != "" {
					last = node
				}

				lastUntil = until

				continue
			}

			emptied = true

			continue
		}

		sent, err := e.deleteStep(ctx, current, authority)
		deleted = deleted || sent

		switch {
		case errors.Is(err, errTargetGone):
			return e.finish(ctx, r, deleted)
		case err != nil:
			return err
		}

		// EFS STILL DESCRIBES IT, as it does for a few seconds after a delete it took: claimed and asked
		// again.
		if err := e.sleep(ctx, removalGoneWait); err != nil {
			return err
		}
	}
}

// emptyStep has one node empty r's home through its target, for at most homeEmptyWindow, and answers
// whether the home was read back empty, and otherwise the node asked and until when it may run, where
// its answer was not one; a node's answer of more to remove is recorded and answered not done.
func (e efsRemoval) emptyStep(ctx context.Context, r alloc.HomeRemoval, authority, last string,
) (bool, string, time.Time, error) {
	stepCtx, cancel := context.WithTimeout(ctx, removalStepBound)
	defer cancel()

	at := e.now()

	if err := e.ledger.AttemptHomeRemoval(stepCtx, r.ID, r.Phase, r.Target, at.Add(removalStepFence)); err != nil {
		return false, "", time.Time{}, fmt.Errorf("the removal moved while it was read, so nothing was sent: %w", err)
	}

	if err := e.holds(stepCtx, r.Target, authority); err != nil {
		return false, "", time.Time{}, err
	}

	home, gone, err := e.homes.RemovalHome(stepCtx, agentauth.Owner{Org: r.Org, User: r.User}, r.ID, r.Target)

	switch {
	case err != nil:
		return false, "", time.Time{}, fmt.Errorf("its access point %s could not be proved the owner's home: %w",
			r.Target, err)
	case gone:
		return false, "", time.Time{}, errTargetGone
	case home.EFS == nil:
		return false, "", time.Time{}, fmt.Errorf("access point %s was answered with no EFS home", r.Target)
	}

	until := at.Add(homeEmptyWindow)

	reply, err := e.empty(stepCtx, HomeEmptyAsk{Removal: r.ID, FileSystem: e.homes.FileSystem(), Home: *home.EFS,
		NotAfter: until, After: last})

	switch {
	case err != nil:
		return false, "", time.Time{}, fmt.Errorf("%w; run the command again once %s has passed", err,
			until.UTC().Format(time.RFC3339))
	case reply.Answer == nil:
		// THE NEXT NODE IS ASKED, ONCE THIS ONE'S WINDOW HAS PASSED.
		return false, reply.Node, until, e.note(ctx, r.ID, reply.Unanswered+"; the next node is asked")
	}

	answer := *reply.Answer

	switch answer.Outcome {
	case nodeapi.HomeEmptyDone:
	case nodeapi.HomeEmptyPartial:
		return false, "", time.Time{}, e.note(ctx, r.ID, fmt.Sprintf("node %s removed %d entries of the home and has "+
			"more to remove; this run goes on", reply.Node, answer.Removed))
	case nodeapi.HomeEmptyStuck:
		return false, "", time.Time{}, fmt.Errorf("node %s removed %d entries of the home and found one it could not "+
			"remove, or one on another file system; nothing is deleted while the home holds it", reply.Node,
			answer.Removed)
	default:
		return false, "", time.Time{}, fmt.Errorf("node %s answered an emptying billet does not define", reply.Node)
	}

	detail := fmt.Sprintf("node %s read the home back empty through access point %s (%d entries removed in its "+
		"last step); the access point is deleted next", reply.Node, r.Target, answer.Removed)

	record, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelRecord()

	// A RUN'S OWN PROOF, recorded where it moves the removal on and noted where it was emptied before.
	if r.Phase == alloc.HomeRemovalAdmitted {
		err = e.ledger.MarkHomeRemovalEmptied(record, r.ID, r.Target, detail)
	} else {
		err = e.ledger.NoteHomeRemoval(record, r.ID, detail)
	}

	return err == nil, "", time.Time{}, err
}

// deleteStep deletes r's target, claimed and its authority read first, and answers whether it sent the
// delete, and errTargetGone once EFS answers the target gone by its id.
func (e efsRemoval) deleteStep(ctx context.Context, r alloc.HomeRemoval, authority string) (bool, error) {
	stepCtx, cancel := context.WithTimeout(ctx, removalStepBound)
	defer cancel()

	if err := e.ledger.ClaimHomeRemovalDeleting(stepCtx, r.ID, r.Target, e.now().Add(removalStepFence)); err != nil {
		return false, fmt.Errorf("the removal moved while it was read, so nothing was deleted: %w", err)
	}

	if err := e.holds(stepCtx, r.Target, authority); err != nil {
		return false, err
	}

	gone, err := e.homes.DeleteHome(stepCtx, r.Target)

	switch {
	case err != nil:
		return true, fmt.Errorf("the home is emptied, and its access point %s is not yet proved gone: %w", r.Target,
			err)
	case gone:
		return true, errTargetGone
	}

	return true, nil
}

// holds answers nil while target carries this run's authority, the one thing a step is sent on;
// errTargetGone where EFS answers it gone by its id; and otherwise what stops the run.
func (e efsRemoval) holds(ctx context.Context, target, authority string) error {
	auth, other, err := e.homes.RemovalAuthority(ctx, target, authority)

	switch {
	case err != nil:
		return fmt.Errorf("whether access point %s still carries this run's authority could not be told, so nothing "+
			"more is done: %w", target, err)
	case auth == authorityHeld:
		return nil
	case auth == authorityGone:
		return errTargetGone
	case auth == authorityOther && other != "":
		return fmt.Errorf("access point %s carries another authority (%s): another run of this command, or an "+
			"abandon, took it, so this run does nothing more", target, other)
	default:
		return fmt.Errorf("access point %s carries no removal's authority: an abandon took it off, so this run does "+
			"nothing more", target)
	}
}

// gone is a removal whose access point EFS answers gone by its id, which this run did not delete. Only
// one whose delete it had claimed (deleting) is done: an earlier run's delete landed, its answer lost.
// One admitted was never emptied, and one emptied never claimed a delete, so whoever took the access
// point away, the files under it may remain, and its operator abandons it.
func (e efsRemoval) gone(ctx context.Context, r alloc.HomeRemoval) error {
	current, found, err := e.ledger.HomeRemoval(ctx, r.ID)

	switch {
	case err != nil:
		return err
	case !found || !current.Open:
		return nil
	case current.Phase != alloc.HomeRemovalDeleting:
		return fmt.Errorf("its access point %s is gone, and this removal never deleted it, so whatever the file "+
			"system keeps there cannot be reached or told from here; abandon this removal (billet workspaces homes "+
			"abandon) and see to the home by hand", r.Target)
	}

	return e.finish(ctx, r, false)
}

// finish records r done, its access point proved gone by id, deleted by this run or by an earlier one.
func (e efsRemoval) finish(ctx context.Context, r alloc.HomeRemoval, byThisRun bool) error {
	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	detail := fmt.Sprintf("the home was read back empty through the owner's own access point %s, and the access "+
		"point is deleted and proved gone by id; the home's empty directory is all that remains", r.Target)
	if !byThisRun {
		detail = fmt.Sprintf("the home was read back empty through the owner's own access point %s, and the access "+
			"point, whose delete this removal claimed, is proved gone by id", r.Target)
	}

	if err := e.ledger.FinishHomeRemoval(record, r.ID, detail); err != nil {
		return fmt.Errorf("%w: %w", ErrHomeGoneUnrecorded, err)
	}

	return nil
}

// note records what a run said of removal id, which stays open.
func (e efsRemoval) note(ctx context.Context, id, detail string) error {
	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	return e.ledger.NoteHomeRemoval(record, id, detail)
}

// newRemovalRun is a run's own authority: 128 random bits, in hex.
func newRemovalRun() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("make a run's authority: %w", err)
	}

	return hex.EncodeToString(b), nil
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
	AbandonHomeRemoval(ctx context.Context, id, by string) error
}

// AbandonHomeRemoval is `billet workspaces homes abandon`: an operator gives up open removal id, asked
// by by. An EFS removal's abandon waits out whatever step of a run may still run, then takes any tag
// of its off its access point, read back, so a run still under way stops before its next step, and
// only then abandons it, refused again by the ledger on the same window. Where this control plane no
// longer reaches the file system the removal was admitted at, its operator takes the tag off by hand
// and says so (untaggedByHand); otherwise it is refused.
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

	if r.AttemptedUntil != "" {
		until, err := time.Parse(time.RFC3339Nano, r.AttemptedUntil)

		switch {
		case err != nil:
			return fmt.Errorf("removal %s's window %q does not read, so whether a step of it still runs cannot be "+
				"told: %w", id, r.AttemptedUntil, err)
		case until.After(now):
			return fmt.Errorf("%w: a run of removal %s may still be running until %s; abandon it after",
				alloc.ErrHomeRemovalRefused, id, r.AttemptedUntil)
		}
	}

	switch {
	case homes != nil && homes.Where() == r.Place:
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
