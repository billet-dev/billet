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
	// State is the owner's home as a removal is admitted for it: its incarnation, "" on proof it is absent
	// (#2278), its generation and whether it holds its guard (#2244).
	State(ctx context.Context, owner agentauth.Owner) (ceph.HomeState, error)
	// Remove removes the owner's home only while it is as admitted, marking it as being removed by removal and
	// deleting its guard under ready, and asking ready again before `rm` (ceph.Homes.Remove).
	Remove(ctx context.Context, owner agentauth.Owner, admitted ceph.HomeState, removal string,
		ready func(context.Context) (context.Context, context.CancelFunc, error)) error
	// Where is the cluster, volume and group a home is reached at, which a removal is
	// admitted and proved at.
	Where(ctx context.Context) (string, error)
	// PinWhere binds every command ctx's operation runs to one cluster and answers where homes are reached there
	// (#2369, ceph.Homes.PinWhere).
	PinWhere(ctx context.Context) (context.Context, string, error)
	// Namespace is the RADOS namespace the owner's home's objects are in, which its removal does not check.
	Namespace(owner agentauth.Owner) string
}

// THE CLUSTER'S CLIENT IS ONE, held here, since a removal finds it by assertion.
var _ homeRemoverClient = (*ceph.Homes)(nil)

// homeRemovalLedger is what a removal asks of the ledger: the allocator, or a test's.
type homeRemovalLedger interface {
	BeginCephFSHomeRemoval(ctx context.Context, org, user int64, place, incarnation string, guard alloc.HomeGuard,
		by string) (alloc.HomeRemoval, error)
	ResumeCephFSHomeRemoval(ctx context.Context, id string, org, user int64, place, incarnation string,
		guard alloc.HomeGuard, by string) (alloc.HomeRemoval, error)
	OpenHomeRemoval(ctx context.Context, org, user int64) (alloc.HomeRemoval, bool, error)
	ClaimHomeRemovalRun(ctx context.Context, id, target, run string, until time.Time) error
	ClaimCephFSHomeRemovalDeleting(ctx context.Context, id, target, run string, until time.Time) error
	NoteHomeRemovalOfRun(ctx context.Context, id, run, detail string) error
	FinishHomeRemovalOfRun(ctx context.Context, id, target, run, by, detail string) error
	HomeRemoval(ctx context.Context, id string) (alloc.HomeRemoval, bool, error)
	OwedComputeHomesOf(ctx context.Context, org, user int64) (int64, error)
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
func RemoveHome(ctx context.Context, cfg *config.Config, a *alloc.Allocator, ledger LedgerBinding, org,
	user int64, by string,
) (alloc.HomeRemoval, error) {
	return RemoveHomeRemoval(ctx, cfg, a, ledger, org, user, by, "")
}

// LedgerBinding is what a removal asks of the ledger's handle beside the allocator: the deployment the ledger is
// bound to (state.DB).
type LedgerBinding interface {
	DeploymentBinding(ctx context.Context) (string, error)
}

// RemoveHomeRemoval is RemoveHome held to removal, where it names one: that removal, open as it is
// carried on, or nothing, never another admitted in its place (alloc.ResumeHomeRemoval).
func RemoveHomeRemoval(ctx context.Context, cfg *config.Config, a *alloc.Allocator, ledger LedgerBinding, org,
	user int64, by, removal string,
) (alloc.HomeRemoval, error) {
	backend := cfg.HomesBackend()
	if backend != config.HomesCephFS && backend != config.HomesEFS {
		return alloc.HomeRemoval{}, fmt.Errorf("%w: server.workspaces.homes names no backend, so no home was made",
			ErrHomeRemovalUnavailable)
	}

	// ONE IDENTITY, READ ONCE, AND THE LEDGER PROVED ITS OWN (#2278): a removal decides from the ledger that nothing
	// holds the home, so a ledger not proved this deployment's (one a wrong DSN reached, which an operator's open
	// takes while it is bound to none) would let it remove a home another ledger's workspaces hold; and the home is
	// named from this same identity, never one read again.
	deployment, err := homesDeployment(cfg.Server.IdentityDir, cfg.Server.DeploymentID)
	if err != nil {
		return alloc.HomeRemoval{}, err
	}

	if err := ledgerOf(ctx, ledger, deployment); err != nil {
		return alloc.HomeRemoval{}, err
	}

	if backend == config.HomesEFS {
		return removeEFSHomeOf(ctx, cfg, a, deployment, org, user, by, removal)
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

	controller := socketController{cfg: cfg, deployment: deployment, holder: func(ctx context.Context) string {
		name, _, err := a.ControllerClaim(ctx)
		if err != nil {
			return ""
		}

		return name
	}}

	return removeHomeOf(ctx, a, controller, remover, org, user, by, removal, time.Now, sleepCtx)
}

// homesDeployment is the deployment identity a CephFS home's name is made from, read and never minted: an
// identity directory that holds none names no home this deployment made, and one minted here would name another
// subvolume, whose absence would prove nothing of the owner's home (#2278).
func homesDeployment(identityDir, configured string) (string, error) {
	deployment, found, err := state.PeekServerDeploymentID(identityDir, configured)

	switch {
	case err != nil:
		return "", err
	case !found:
		return "", fmt.Errorf("%w: %s holds no deployment identity, which a home's name is made from, so no home of "+
			"this deployment's can be named; restore it before a home is removed", ErrHomeRemovalUnavailable,
			identityDir)
	}

	return deployment, nil
}

// ledgerOf is nil only on the ledger's own word that it is deployment's: bound to it, never to none or another.
func ledgerOf(ctx context.Context, ledger LedgerBinding, deployment string) error {
	if ledger == nil {
		return fmt.Errorf("%w: no ledger was opened to remove a home against", ErrHomeRemovalUnavailable)
	}

	bound, err := ledger.DeploymentBinding(ctx)

	switch {
	case err != nil:
		return fmt.Errorf("which deployment the ledger is bound to could not be read, so no home is removed: %w", err)
	case bound == "":
		return fmt.Errorf("%w: the ledger is bound to no deployment, which its controller records when it claims, so "+
			"it is not proved this deployment's, and no home is removed from what it holds", ErrHomeRemovalUnavailable)
	case bound != deployment:
		return fmt.Errorf("%w: the ledger is bound to deployment %s and this host's identity is %s, so no home is "+
			"removed from what it holds", ErrHomeRemovalUnavailable, bound, deployment)
	}

	return nil
}

// beforeAdmission is a run that stopped on err before anything was admitted: the owner's open removal named beside
// it, since starts wait on it while it stays open, so its operator goes on with it by its id; one named, only as
// itself, refused where it is not the open one; and a ledger that could not be read said as that, never as none.
func beforeAdmission(ctx context.Context, a homeRemovalLedger, org, user int64, expect string, err error) (
	alloc.HomeRemoval, error,
) {
	open, found, openErr := a.OpenHomeRemoval(ctx, org, user)

	switch {
	case openErr != nil && expect != "":
		// COULD-NOT-TELL WHETHER THE ONE NAMED IS OPEN, said as that beside the cluster's answer.
		return alloc.HomeRemoval{}, errors.Join(err, fmt.Errorf("whether removal %s is open could not be read: %w",
			expect, openErr))
	case openErr != nil:
		// COULD-NOT-TELL WHETHER ONE IS OPEN, which may be holding the owner's workspaces: never said as none.
		return alloc.HomeRemoval{}, errors.Join(err, fmt.Errorf("whether a removal of the owner's home is open "+
			"could not be read: %w", openErr))
	case !found && expect != "":
		return alloc.HomeRemoval{}, fmt.Errorf("%w: removal %s is not open, and the owner has no open removal; "+
			"none is begun in its place", alloc.ErrHomeRemovalRefused, expect)
	case found && expect != "" && open.ID != expect:
		return alloc.HomeRemoval{}, fmt.Errorf("%w: removal %s is not open, and the owner's open removal is %s; "+
			"none is begun in its place", alloc.ErrHomeRemovalRefused, expect, open.ID)
	case found:
		err = fmt.Errorf("removal %s is open and waits for this: %w", open.ID, err)
	}

	if errors.Is(err, ceph.ErrRemovalUnavailable) {
		return open, fmt.Errorf("%w: %w", ErrHomeRemovalUnavailable, err)
	}

	return open, err
}

// removeHomeOf is RemoveHomeRemoval over a ledger, a cluster and a clock a test replaces.
//
// A RUN OF ITS OWN, AS AN EFS REMOVAL'S IS (#2274): the removal is claimed by this run's id with a window,
// moved to deleting while the run holds it, the cluster asked to remove the subvolume only inside a deadline
// taken before the claim and ending inside its window, and recorded done only while the run holds it. A second
// run, or an abandon, is refused while the window is open, and one that waits it out finds nothing of this
// run's still asked; a run that waited past its own window asks nothing, since its deadline has passed.
//
// A RUN THAT TAKES OVER A REMOVAL ANOTHER RUN LEFT DELETING waits a step's whole window first, under its own
// claim, before it asks the cluster anything: the other run asked the cluster, if at all, within a step's bound
// of its own deadline, which no clock moves, while the window it was judged gone by is another host's clock's
// to read; so the two never ask together, nor this one after the other's removal was finished and the owner
// given a new home, while the hosts' clocks agree to within the wait less the bound (over two minutes).
func removeHomeOf(ctx context.Context, a homeRemovalLedger, controller removalController, homes homeRemoverClient,
	org, user int64, by, expect string, now func() time.Time, sleep func(context.Context, time.Duration) error,
) (alloc.HomeRemoval, error) {
	// WHO CARRIES IT OUT IS ONE THE TRAIL CAN RECORD, asked before anything is removed.
	if err := alloc.CheckHomeRemovalOperator(by); err != nil {
		return alloc.HomeRemoval{}, err
	}

	// NO CONTROLLER, NO REMOVAL (#2295), asked before one is admitted, which would hold the owner's workspaces.
	if err := controller.Ready(ctx); err != nil {
		return beforeAdmission(ctx, a, org, user, expect, err)
	}

	if err := homes.RemovalAvailable(ctx); err != nil {
		return beforeAdmission(ctx, a, org, user, expect, err)
	}

	place, err := homes.Where(ctx)
	if err != nil {
		return beforeAdmission(ctx, a, org, user, expect,
			fmt.Errorf("where the home is reached could not be told: %w", err))
	}

	begin := a.BeginCephFSHomeRemoval
	if expect != "" {
		begin = func(ctx context.Context, org, user int64, place, incarnation string, guard alloc.HomeGuard,
			by string,
		) (alloc.HomeRemoval, error) {
			return a.ResumeCephFSHomeRemoval(ctx, expect, org, user, place, incarnation, guard, by)
		}
	}

	// BOUND TO THE HOME THERE NOW (#2278), by its incarnation, read before it is admitted: a home made again
	// under the same name is another, which this removal is never carried out against. None for a home absent,
	// and a resume that reads none finishes only on its absence's proof. AND TO ITS GENERATION AND GUARD (#2244),
	// read with it: a home given again since is refused, and a guarded home's guard is what its run deletes.
	read, err := homes.State(ctx, agentauth.Owner{Org: org, User: user})
	if err != nil {
		return beforeAdmission(ctx, a, org, user, expect,
			fmt.Errorf("which home the owner has could not be told: %w", err))
	}

	removal, err := begin(ctx, org, user, place, read.Incarnation,
		alloc.HomeGuard{Generation: read.Generation, Guarded: read.Guarded}, by)

	switch {
	case err != nil && removal.ID != "":
		// AN ADMISSION WHOSE COMMIT DID NOT ANSWER may or may not be recorded, and its id is what goes on with it.
		return removal, errors.Join(err, fmt.Errorf("%w: whether removal %s was admitted", ErrRemovalUnread,
			removal.ID))
	case err != nil:
		return alloc.HomeRemoval{}, err
	}

	// A RECORD THIS LEDGER NEVER WROTE IS ACTED ON NOT AT ALL.
	if _, err := removal.Window(); err != nil {
		return removal, err
	}

	run, err := newRemovalRun()
	if err != nil {
		return removal, err
	}

	// A TAKEOVER'S WAIT, decided by the phase the removal was read in and claimed for long enough to hold it.
	takeover := removal.Phase == alloc.HomeRemovalDeleting

	var wait time.Duration
	if takeover {
		wait = removalStepFence
	}

	claimCtx, cancelClaim := context.WithTimeout(ctx, removalStepBound)
	defer cancelClaim()

	runErr := a.ClaimHomeRemovalRun(claimCtx, removal.ID, removal.Target, run, now().Add(wait+removalStepFence))
	claimed := runErr == nil

	// THE PHASE IT WAS CLAIMED IN: one another run moved to deleting since it was read is a takeover this run
	// did not wait for, so it asks nothing.
	if claimed {
		held, found, err := a.HomeRemoval(claimCtx, removal.ID)

		_, windowErr := held.Window()

		switch {
		case err != nil:
			runErr = fmt.Errorf("%w: removal %s could not be read once claimed: %w", ErrRemovalUnread, removal.ID,
				err)
		case !found || !held.Open || held.Run != run:
			runErr = fmt.Errorf("%w: this run does not hold removal %s once it claimed it", alloc.ErrHomeRemovalRefused,
				removal.ID)
		case windowErr != nil:
			runErr = windowErr
		case held.Phase == alloc.HomeRemovalDeleting && !takeover:
			runErr = fmt.Errorf("%w: another run moved removal %s to deleting since it was read, so this one asks "+
				"nothing; run the command again, which waits that run out", alloc.ErrHomeRemovalRefused, removal.ID)
		}
	}

	if claimed && runErr == nil && takeover {
		runErr = sleep(ctx, wait)
	}

	// THE RUN'S DEADLINE, TAKEN BEFORE ITS DELETE'S CLAIM, AND ITS WINDOW AFTER IT: every ask of the cluster runs
	// inside the deadline, which ends before the window the claim records.
	stepCtx, cancelStep := context.WithTimeout(ctx, removalStepBound)
	defer cancelStep()

	until := now().Add(removalStepFence)

	if claimed && runErr == nil {
		runErr = a.ClaimCephFSHomeRemovalDeleting(stepCtx, removal.ID, removal.Target, run, until)
	}

	asked := claimed && runErr == nil
	if asked {
		// STILL THIS RUN'S, AT ITS DELETE, read from the ledger just before the cluster is asked: what no clock
		// here can prove, that no other run or abandon has since carried the removal out or ended it.
		stillHeld := func(ctx context.Context) error {
			current, found, err := a.HomeRemoval(ctx, removal.ID)

			switch {
			case err != nil:
				return fmt.Errorf("%w: removal %s could not be read before the cluster was asked: %w",
					ErrRemovalUnread, removal.ID, err)
			case !found || !current.Open || current.Run != run || current.Phase != alloc.HomeRemovalDeleting:
				return fmt.Errorf("%w: removal %s is no longer this run's at its delete, so the cluster was asked "+
					"nothing", alloc.ErrHomeRemovalRefused, removal.ID)
			case current.Org != removal.Org || current.User != removal.User || current.Backend != removal.Backend ||
				current.Place != removal.Place || current.Target != removal.Target || current.Guard != removal.Guard ||
				current.RequestedBy != removal.RequestedBy || current.RequestedAt != removal.RequestedAt:
				// WHAT ITS ADMISSION WROTE, NEVER MOVED: a record naming another owner or place now is no removal this
				// run may carry out, whatever its run says.
				return fmt.Errorf("%w: %w: removal %s now names another owner, place or admission than it was "+
					"admitted with, so the cluster was asked nothing", alloc.ErrHomeRemovalRefused,
					alloc.ErrHomeRemovalDamaged, removal.ID)
			}

			// ITS WINDOW AT LEAST THE ONE THIS RUN RECORDED: a shorter one is a ledger put back to before it, and
			// what this run's ask is bounded by is no longer what the ledger holds.
			window, err := current.Window()

			switch {
			case err != nil:
				return err
			case window.Round(0).Before(until.Round(0)):
				return fmt.Errorf("%w: removal %s's window reads %s, shorter than this run recorded, so the cluster "+
					"was asked nothing", alloc.ErrHomeRemovalRefused, removal.ID, current.AttemptedUntil)
			}

			// NO KEY OWED SINCE ITS ADMISSION (#1279): one a restored ledger forgot is recorded owed before it is
			// deauthorized, and leaves the cluster's list before its sessions are proved evicted, so the list alone
			// would let the home go from under a guest that still writes to it.
			owed, err := a.OwedComputeHomesOf(ctx, removal.Org, removal.User)

			switch {
			case err != nil:
				return fmt.Errorf("%w: whether a key to the home is still owed could not be read, so the cluster was "+
					"asked nothing: %w", ErrRemovalUnread, err)
			case owed > 0:
				return fmt.Errorf("%w: %d key(s) to the home were found and are still owed their revocation, so the "+
					"cluster was asked nothing; the control plane revokes each, and the command can be run again after "+
					"that", alloc.ErrHomeRemovalRefused, owed)
			}

			// AND THE ACTIVE CONTROLLER'S LEDGER SAYS THE SAME (#2295), asked last: every check above read the
			// ledger this command was pointed at, which a copy of the deployment's answers as well.
			return controller.Holds(ctx, current)
		}

		runErr = askCephFSRemoval(stepCtx, homes, removal, read.Incarnation, org, user,
			until.Add(removalStepBound-removalStepFence),
			now, stillHeld)
	}

	// THE RECORD, whatever became of the run's deadline: only while the run holds the removal.
	record, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelRecord()

	// THE NAMESPACE IS UNCHECKED, and said so: the purge takes the file system's own objects, and one written into
	// it raw outlives it, which this control plane holds no cap to list (measured on 20.2.3, 2026-12-20).
	ns := homes.Namespace(agentauth.Owner{Org: org, User: user})
	done := fmt.Sprintf("the home's subvolume is proved absent, removed by this run or gone before it, and every key "+
		"the ledger owed to it was revoked before. Its RADOS namespace %s is unchecked, and every home made again "+
		"under its name shares it: only with every controller stopped, its standbys too, so nothing makes the home "+
		"again, while no "+
		"home of that name is there and the volume reports no pending subvolume deletion, list it with an "+
		"administrator's key (rados -p <data pool> -N %s ls) and remove what it holds by name; otherwise leave it",
		ns, ns)

	switch {
	case asked && runErr == nil:
		if err := a.FinishHomeRemovalOfRun(record, removal.ID, removal.Target, run, by, done); err != nil {
			runErr = fmt.Errorf("%w: %w", ErrHomeGoneUnrecorded, err)
		}
	case claimed && runErr != nil && !errors.Is(runErr, alloc.ErrHomeRemovalRefused):
		// THE REMOVAL STAYS OPEN, saying what could not be told, only while this run holds it; a run refused, or
		// overtaken, writes nothing over the record it no longer holds.
		if noteErr := a.NoteHomeRemovalOfRun(record, removal.ID, run,
			"the home's removal could not be proved: "+runErr.Error()); noteErr != nil &&
			!errors.Is(noteErr, alloc.ErrHomeRemovalRefused) {
			runErr = errors.Join(runErr, noteErr)
		}
	}

	// AS IT STANDS NOW, read again whatever the run did; one that could not be read is said so, never
	// taken for the record read before.
	got, found, err := a.HomeRemoval(record, removal.ID)

	switch {
	case err != nil:
		return removal, errors.Join(runErr, fmt.Errorf("%w: removal %s: %w", ErrRemovalUnread, removal.ID, err))
	case !found:
		return removal, errors.Join(runErr, fmt.Errorf("%w: removal %s is not recorded", ErrRemovalUnread,
			removal.ID))
	}

	// A RECORD THAT DOES NOT READ AS ONE THIS LEDGER WRITES says so, never taken for done or open.
	if _, err := got.Window(); err != nil {
		return got, errors.Join(runErr, err)
	}

	if errors.Is(runErr, ErrHomeGoneUnrecorded) && got.Removed {
		// A FINISH WHOSE ANSWER WAS LOST, read back recorded removed, is done.
		return got, nil
	}

	return got, runErr
}

// askCephFSRemoval asks the cluster to remove owner org/user's subvolume and proves it gone, at the place
// removal was admitted at, only before stop by now's clock, the wall clock the ledger's window is on: a
// run's deadline is the monotonic clock's, which a step of the wall clock does not move, so the time left
// is read again on the wall clock just before the cluster is asked, and the ask is bounded by it.
func askCephFSRemoval(ctx context.Context, homes homeRemoverClient, removal alloc.HomeRemoval, read string,
	org, user int64, stop time.Time, now func() time.Time, stillHeld func(context.Context) error,
) error {
	// THE TIME LEFT IS AN INSTANT, anchored where it was read: a pause after reading it spends it, rather than
	// starting it afresh, and a command is not started once it has passed.
	measured := time.Now()

	left := stop.Round(0).Sub(now().Round(0))
	if left <= 0 || ctx.Err() != nil {
		return fmt.Errorf("the run's claim of removal %s had no time left by this host's clock, so the cluster was "+
			"asked nothing; run the command again", removal.ID)
	}

	askCtx, cancel := context.WithDeadline(ctx, measured.Add(left))
	defer cancel()

	// THE PLACE AGAIN, after any wait and the delete's claim and under the ask's own deadline: a control plane
	// that reaches another cluster now would ask it, where the removal's home is not. AND BOUND THERE (#2369):
	// every command the removal and its proof run is sent that cluster's monitors alone, so a configuration moved
	// while it runs can never have it remove another cluster's home.
	pinned, where, err := homes.PinWhere(askCtx)
	if err := placeIs(where, err, removal.Place, "so the cluster was asked nothing"); err != nil {
		return err
	}

	askCtx = pinned

	// READY IS ASKED BY THE CLUSTER'S CLIENT AFTER IT HAS READ THE HOME AND BEFORE ITS REMOVAL IS SENT, so what can
	// lapse while the cluster is read (the run's claim, the wall clock's time) is checked after every answer and
	// before the one command that destroys.
	var removalDeadline time.Time

	ready := func(ctx context.Context) (context.Context, context.CancelFunc, error) {
		if err := stillHeld(ctx); err != nil {
			return nil, nil, err
		}

		// THE WALL CLOCK READ AGAIN, which a suspended host's monotonic clock does not follow, and what it leaves
		// anchored, as the first allowance is, to the instant it was read: the removal is held to the less of the
		// two deadlines, so a host that slept part of its window asks under no more than the wall clock leaves.
		remeasured := time.Now()
		wallLeft := stop.Round(0).Sub(now().Round(0))

		rmCtx, cancelLeft := context.WithDeadline(ctx, remeasured.Add(wallLeft))

		// ITS DEADLINE READ HERE, never only its cancellation, which a timer delivers when it runs: a run that
		// stalled past its deadline before this reads it passed.
		if d, ok := rmCtx.Deadline(); rmCtx.Err() != nil || !ok || time.Until(d) <= 0 || wallLeft <= 0 {
			cancelLeft()

			return nil, nil, fmt.Errorf("the run's claim of removal %s ran out before the cluster was asked to "+
				"remove it, so it was asked nothing; run the command again", removal.ID)
		}

		removalDeadline, _ = rmCtx.Deadline()

		return rmCtx, cancelLeft, nil
	}

	// ONLY THE INCARNATION IT WAS ADMITTED FOR: another, or a home there for a removal bound to none, is not the
	// home it was asked for, and is refused for an operator to abandon. AND ONLY ONE THIS RUN READ THERE: a run that
	// read the home absent when it began proves its absence and removes nothing, so a removal it went on with,
	// opened since for a home given since, is never carried out on that read.
	asked := ceph.HomeState{Incarnation: removal.Target, Generation: removal.Guard.Generation,
		Guarded: removal.Guard.Guarded}
	if read == "" {
		asked = ceph.HomeState{}
	}

	// THE HOME MARKED AS BEING REMOVED BY THIS REMOVAL before its guard goes (#2244), which no start gives again.
	if err := homes.Remove(askCtx, agentauth.Owner{Org: org, User: user}, asked, removal.ID, ready); err != nil {
		if read == "" && removal.Target != "" && errors.Is(err, ceph.ErrRemovalUnbound) {
			return fmt.Errorf("%w, so nothing was asked; run the command again with --removal %s, which reads it "+
				"afresh", ErrHomeAppeared, removal.ID)
		}

		if errors.Is(err, ceph.ErrHomeGivenSince) || errors.Is(err, ceph.ErrRemovalUnbound) {
			return fmt.Errorf("%w; abandon it (billet workspaces homes abandon %s --by NAME) and ask for the home's "+
				"removal again", err, removal.ID)
		}

		return err
	}

	// A REMOVAL ANSWERED WITHOUT READY'S WORD proves nothing this run may record.
	if removalDeadline.IsZero() {
		return fmt.Errorf("the cluster's client answered removal %s without asking whether the run still held it, "+
			"so its answer proves nothing", removal.ID)
	}

	// THE PROOF IS THE PLACE'S IT WAS ADMITTED AT: a cluster this control plane reached
	// another way while it removed proves nothing of the home there. Read within the deadline ready answered,
	// the shorter.
	proofCtx, cancelProof := context.WithDeadline(askCtx, removalDeadline)
	defer cancelProof()

	return samePlace(proofCtx, homes, removal.Place, "so its removal proves nothing")
}

// samePlace is nil where the cluster is reached at place now; otherwise it says where it is reached, or that
// that could not be read, and what follows from it.
func samePlace(ctx context.Context, homes homeRemoverClient, place, follows string) error {
	where, err := homes.Where(ctx)

	return placeIs(where, err, place, follows)
}

// placeIs is nil where where, read with err, is place; otherwise it says where it is reached, or that that could
// not be read, and what follows from it.
func placeIs(where string, err error, place, follows string) error {
	switch {
	case err != nil:
		return fmt.Errorf("where the home is reached could not be read, %s: %w", follows, err)
	case where != place:
		return fmt.Errorf("the home is reached at %q now, and its removal was admitted at %s, %s", where, place,
			follows)
	}

	return nil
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
	BeginHomeRemoval(ctx context.Context, org, user int64, backend, place, target, by string) (alloc.HomeRemoval,
		error)
	ResumeHomeRemoval(ctx context.Context, id string, org, user int64, backend, place, target, by string) (
		alloc.HomeRemoval, error)
	WorkspaceNodes(ctx context.Context) ([]alloc.WorkspaceNode, error)
	EFSHomeProbes(ctx context.Context) ([]alloc.EFSHomeProbe, error)
	HomeRemoval(ctx context.Context, id string) (alloc.HomeRemoval, bool, error)
	ClaimHomeRemovalRun(ctx context.Context, id, target, run string, until time.Time) error
	AttemptHomeRemoval(ctx context.Context, id, phase, target, run string, until time.Time) error
	MarkHomeRemovalEmptied(ctx context.Context, id, target, run, detail string) error
	ClaimHomeRemovalDeleting(ctx context.Context, id, target, run string, until time.Time) error
	NoteHomeRemovalOfRun(ctx context.Context, id, run, detail string) error
	FinishHomeRemovalOfRun(ctx context.Context, id, target, run, by, detail string) error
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
	DeleteHome(ctx context.Context, target, authority string) (bool, error)
}

// homeEmptier asks a node, through this host's control plane, to empty a home: EmptyHomeThrough, or a
// test's.
type homeEmptier func(ctx context.Context, ask HomeEmptyAsk) (HomeEmptyReply, error)

// The bounds of a run of an EFS home's removal (#1465), each from the instant its step is claimed:
// removalStepFence is how long the step is recorded to run, which another run and an abandon wait out;
// removalStepBound the deadline of everything the step sends, well inside its fence; removalTagBound
// the deadline of a tag's call and its read back; homeEmptyWindow what a node's emptying is given,
// ended on the node by its NotAfter, well inside the step's bound; and removalUntagBound the bound of an
// abandon's untag and its read back. A run takes at most maxEmptyAsks emptyings a node answered,
// maxUnansweredAsks that none answered and maxDeleteTries deletes, each its own budget, so nodes that
// fail never spend what an answer or a delete needs; and removalGoneWait is how long a delete EFS took
// is waited for between reads.
const (
	removalStepFence  = 2 * time.Minute
	removalStepBound  = 105 * time.Second
	removalTagBound   = 60 * time.Second
	homeEmptyWindow   = 60 * time.Second
	removalUntagBound = 45 * time.Second
	maxEmptyAsks      = 30
	maxUnansweredAsks = 64
	maxDeleteTries    = 24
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
	// expect, where it names one, is the removal the operator carries on: that removal, open as it is read,
	// or nothing, never one admitted in its place.
	expect string
}

// removeEFSHomeOf is RemoveHome for EFS homes, which its operator's command carries out itself (#1465).
func removeEFSHomeOf(ctx context.Context, cfg *config.Config, a *alloc.Allocator, deployment string, org,
	user int64, by, removal string,
) (alloc.HomeRemoval, error) {
	homes, err := NewEFSHomes(*cfg.Server.Workspaces.Homes.EFS, deployment, a)
	if err != nil {
		return alloc.HomeRemoval{}, err
	}

	empty := func(ctx context.Context, ask HomeEmptyAsk) (HomeEmptyReply, error) {
		return EmptyHomeThrough(ctx, cfg, ask)
	}

	return efsRemoval{ledger: a, homes: homes, empty: empty, now: time.Now, sleep: sleepCtx,
		expect: removal}.remove(ctx, org, user, by)
}

// ErrRemovalElsewhere is an owner's removal open on another backend or file system than this control
// plane's homes: its operator abandons it before another is begun, and running the command again does
// nothing else.
var ErrRemovalElsewhere = errors.New("app: the owner's open removal was begun elsewhere")

// ErrHomeAppeared is a run that read the owner's home absent when it began and found one there when it asked
// (#2278): it proves absence alone, so it removes nothing, whatever the removal it went on with is bound to.
var ErrHomeAppeared = errors.New("app: the home was read absent when this run began, and one is there now")

// ErrRemovalUnread is a run of a removal after which what became of it could not be read: it may be
// done, abandoned or open, and its operator reads it (`billet workspaces homes removals`) before running
// the command again.
var ErrRemovalUnread = errors.New("app: what became of the removal could not be read")

// remove admits the removal of owner org/user's EFS home, bound to the access point the file system
// holds for them, or resumes the one open, and carries it out in this run (#1465). Nothing else carries
// one out, so a removal a ledger restore put back does nothing until an operator runs this again.
//
// AN UNAVAILABLE REMOVAL OPENS NOTHING: one no node can carry out (none at the emptying's wire has
// proved it reaches this file system) would hold the owner's starts for nothing, and one whose access
// point could not be found or told apart is refused. An owner the ledger and the file system hold
// nothing for has nothing to remove, and the removal is recorded done in the transaction that admits
// it (alloc.BeginHomeRemoval), saying so.
//
// AN OPEN REMOVAL IS RESUMED AS IT WAS READ, never admitted again: one abandoned or finished since it
// was read is refused at its run's claim, so an abandon never has a removal begun in its place by a
// command that read the one it gave up.
//
// A RUN THAT DOES NOT FINISH leaves the removal open, saying what it could not tell, and this command
// run again goes on from where it was.
func (e efsRemoval) remove(ctx context.Context, org, user int64, by string) (alloc.HomeRemoval, error) {
	// WHO CARRIES IT OUT IS ONE THE TRAIL CAN RECORD, asked before anything is claimed, tagged or removed: a
	// run whose finish its record would refuse never begins.
	if err := alloc.CheckHomeRemovalOperator(by); err != nil {
		return alloc.HomeRemoval{}, err
	}

	open, found, err := e.ledger.OpenHomeRemoval(ctx, org, user)
	if err != nil {
		return alloc.HomeRemoval{}, err
	}

	r := open

	// THE REMOVAL NAMED, OPEN AS IT IS READ, OR NOTHING: its run's claim is by its id, so one closed since is
	// refused there, and none is admitted in its place.
	switch {
	case e.expect != "" && !found:
		return alloc.HomeRemoval{}, fmt.Errorf("%w: removal %s is not open, and the owner has no open removal; "+
			"none is begun in its place", alloc.ErrHomeRemovalRefused, e.expect)
	case e.expect != "" && open.ID != e.expect:
		return alloc.HomeRemoval{}, fmt.Errorf("%w: removal %s is not open, and the owner's open removal is %s; "+
			"none is begun in its place", alloc.ErrHomeRemovalRefused, e.expect, open.ID)
	}

	switch {
	case found && (open.Backend != config.HomesEFS || open.Place != e.homes.Where()):
		// ONLY THE REMOVAL READ IS EVER CARRIED ON: one begun elsewhere is its operator's to abandon, and
		// none is begun here in its place. Said as it stands now, never as it was read.
		refused := fmt.Errorf("%w: %w: removal %s of this owner's %s home at %s, and this control plane's homes "+
			"are EFS at %s", alloc.ErrHomeRemovalRefused, ErrRemovalElsewhere, open.ID, open.Backend, open.Place,
			e.homes.Where())

		record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()

		current, recorded, readErr := e.ledger.HomeRemoval(record, open.ID)

		switch {
		case readErr != nil:
			return open, errors.Join(refused, fmt.Errorf("%w: removal %s: %w", ErrRemovalUnread, open.ID, readErr))
		case !recorded:
			return open, errors.Join(refused, fmt.Errorf("%w: removal %s is not recorded", ErrRemovalUnread,
				open.ID))
		}

		return current, refused
	case !found:
		if err := efsRemovalAvailable(ctx, e.ledger, e.homes.FileSystem(), e.now()); err != nil {
			return alloc.HomeRemoval{}, err
		}

		target, err := e.homes.RemovalTarget(ctx, agentauth.Owner{Org: org, User: user})
		if err != nil {
			return alloc.HomeRemoval{}, fmt.Errorf("the owner's access point could not be found: %w", err)
		}

		r, err = e.ledger.BeginHomeRemoval(ctx, org, user, config.HomesEFS, e.homes.Where(), target, by)

		switch {
		case err != nil && r.ID != "":
			// AN ADMISSION WHOSE COMMIT DID NOT ANSWER may or may not be recorded.
			return r, errors.Join(err, fmt.Errorf("%w: whether removal %s was admitted", ErrRemovalUnread, r.ID))
		case err != nil || !r.Open:
			return r, err
		}
	}

	run, err := newRemovalRun()
	if err != nil {
		return r, err
	}

	claimed, runErr := e.run(ctx, r, run, by)

	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	// THE REMOVAL STAYS OPEN, saying what could not be told, and a start still waits; only a run that
	// holds it says so, and never one refused or overtaken.
	if runErr != nil && claimed && !errors.Is(runErr, alloc.ErrHomeRemovalRefused) {
		if noteErr := e.ledger.NoteHomeRemovalOfRun(record, r.ID, run, runErr.Error()); noteErr != nil &&
			!errors.Is(noteErr, alloc.ErrHomeRemovalRefused) {
			runErr = errors.Join(runErr, noteErr)
		}
	}

	// AS IT STANDS NOW, read again whatever the run did; one that could not be read is said so, never
	// taken for the record read before.
	got, found, err := e.ledger.HomeRemoval(record, r.ID)

	switch {
	case err != nil:
		return r, errors.Join(runErr, fmt.Errorf("%w: removal %s: %w", ErrRemovalUnread, r.ID, err))
	case !found:
		return r, errors.Join(runErr, fmt.Errorf("%w: removal %s is not recorded", ErrRemovalUnread, r.ID))
	case errors.Is(runErr, ErrHomeGoneUnrecorded) && !got.Open && !got.Abandoned:
		// A FINISH WHOSE ANSWER WAS LOST, read back recorded done, is done.
		return got, nil
	case errors.Is(runErr, ErrHomeGoneUnrecorded) && got.Open && got.Phase != alloc.HomeRemovalDeleting:
		// ITS DELETE'S CLAIM IS NO LONGER RECORDED (the ledger was put back to before it), so running the
		// command again would find the access point gone with nothing to finish it on.
		return got, fmt.Errorf("%w: access point %s is proved gone, and the removal now reads %s, from before its "+
			"delete was claimed: %w", ErrHomeUnreachable, r.Target, got.Phase, runErr)
	}

	return got, runErr
}

// ErrHomeUnreachable is a removal whose access point is gone with no delete of it recorded on the
// removal: whatever the file system keeps at the owner's home can no longer be reached or told from here,
// and its operator sees to it by hand while the removal stays open, so starts of the owner's workspaces
// keep waiting, and only then abandons it.
var ErrHomeUnreachable = errors.New("app: the removal's access point is gone with no delete of it recorded")

// errTargetGone says a removal's access point is gone, by its id.
var errTargetGone = errors.New("the removal's access point is gone")

// efsRun is one run of a removal: its own random id, recorded on the removal when it claims it, and its
// authority on the access point, the removal's id and its own.
type efsRun struct {
	efsRemoval

	id        string
	authority string
	// by is the operator whose command runs it, whom the removal's trail names for what it carries out.
	by string
}

// run carries removal r forward as run until it is done, or a step could not tell, and answers whether
// it claimed the removal:
//
//   - the run claimed while no step of another may still run, and its access point read: one gone
//     where this removal claimed its delete finishes it, and one gone before can no longer be emptied,
//     so its operator abandons it;
//   - the access point tagged with this run's own authority, billet:removal=<id>.<run>, read back;
//   - before every step, the step recorded with the window it may run in, only while this run holds
//     the removal with its window not yet passed, then the tag read again, just before the step is
//     sent, and required to be this run's, so another run or an abandon that took it stops this one;
//   - the home emptied by a node through the access point, its emptied answer this run's own, asked of
//     the next node where one did not answer, once its window has passed;
//   - and only then the access point deleted, on a description that carries this run's tag, and proved
//     gone by id.
func (e efsRemoval) run(ctx context.Context, r alloc.HomeRemoval, run, by string) (bool, error) {
	// A RECORD THIS LEDGER NEVER WROTE, an open removal bound to no access point among them, is said so
	// before anything is claimed or sent.
	if _, err := r.Window(); err != nil {
		return false, err
	}

	// AN OWNER'S REQUEST BOUND THE ACCESS POINT THE LEDGER RECORDS, never one EFS was asked of: before
	// anything of it is touched, EFS is asked as an operator's admission asks it, and the run goes on only
	// where the owner's one access point is still the one bound. An operator's admission proved it so, and
	// no access point is made while a removal is open.
	if r.Phase == alloc.HomeRemovalAdmitted && r.RequestedBy == alloc.OwnerActor(r.User).String() {
		found, err := e.homes.RemovalTarget(ctx, agentauth.Owner{Org: r.Org, User: r.User})

		switch {
		case err != nil:
			return false, fmt.Errorf("whether access point %s, which the owner's request bound, is still their only "+
				"one could not be proved, so nothing is done; run the command again, or abandon the removal: %w",
				r.Target, err)
		case found != r.Target:
			return false, fmt.Errorf("%w: the owner's request bound access point %s, and their access point is now "+
				"%q; abandon the removal", alloc.ErrHomeRemovalRefused, r.Target, found)
		}
	}

	x := efsRun{efsRemoval: e, id: run, authority: r.ID + "." + run, by: by}

	// THE RUN'S WINDOW, AND THE TAG'S DEADLINE INSIDE IT, from before the instant it is recorded.
	tagCtx, cancelTag := context.WithTimeout(ctx, removalTagBound)
	defer cancelTag()

	if err := e.ledger.ClaimHomeRemovalRun(ctx, r.ID, r.Target, run, e.now().Add(removalStepFence)); err != nil {
		return false, err
	}

	switch auth, _, err := e.homes.RemovalAuthority(tagCtx, r.Target, ""); {
	case err != nil:
		return true, fmt.Errorf("access point %s could not be read, so nothing is done; run the command again: %w",
			r.Target, err)
	case auth == authorityGone:
		return true, x.gone(ctx, r)
	case auth != authorityMissing && auth != authorityOther:
		return true, fmt.Errorf("what access point %s carries could not be told, so nothing is done; run the "+
			"command again", r.Target)
	}

	if err := e.homes.AuthorizeRemoval(tagCtx, r.Target, x.authority); err != nil {
		return true, fmt.Errorf("whether access point %s carries this run's authority could not be told, so nothing "+
			"more is done; run the command again: %w", r.Target, err)
	}

	cancelTag()

	var (
		emptied, deleted        bool
		asks, unanswered, tries int
		last                    string
		lastUntil               time.Time
	)

	for {
		current, found, err := e.ledger.HomeRemoval(ctx, r.ID)

		switch {
		case err != nil:
			return true, err
		case !found || !current.Open:
			return true, nil
		}

		if !emptied {
			switch {
			case asks >= maxEmptyAsks:
				return true, fmt.Errorf("the home was not read back empty in %d emptyings; run the command again to "+
					"go on", asks)
			case unanswered >= maxUnansweredAsks:
				return true, fmt.Errorf("%d asks to empty the home went unanswered; see billet check's homes check, "+
					"and run the command again", unanswered)
			}

			// A NODE ASKED BEFORE WHICH DID NOT ANSWER MAY RUN UNTIL ITS WINDOW ENDS: none other is
			// asked to empty the same home before.
			if err := e.sleep(ctx, lastUntil.Sub(e.now())); err != nil {
				return true, err
			}

			out, err := x.emptyStep(ctx, current, last)

			switch {
			case errors.Is(err, errTargetGone):
				return true, x.gone(ctx, current)
			case err != nil:
				return true, err
			}

			switch out.kind {
			case emptyNotTaken:
				unanswered++
				last = out.node
			case emptyUnanswered:
				unanswered++
				last, lastUntil = out.node, out.until
			case emptyPartial:
				asks++
			case emptyDone:
				asks++
				emptied = true
			}

			continue
		}

		if tries >= maxDeleteTries {
			return true, fmt.Errorf("EFS still describes access point %s after %d deletes; run the command again",
				r.Target, tries)
		}

		tries++

		sent, err := x.deleteStep(ctx, current)
		deleted = deleted || sent

		switch {
		case errors.Is(err, errTargetGone):
			return true, x.finish(ctx, r, deleted)
		case err != nil:
			return true, err
		}

		// EFS STILL DESCRIBES IT, as it does for a few seconds after a delete it took: claimed and asked
		// again.
		if err := e.sleep(ctx, removalGoneWait); err != nil {
			return true, err
		}
	}
}

// What became of one emptying: a node took nothing, a node did not answer, or a node answered more to
// remove or the home empty.
const (
	emptyNotTaken = iota + 1
	emptyUnanswered
	emptyPartial
	emptyDone
)

// emptyOutcome is one emptying's: what became of it, the node asked, and until when it may run.
type emptyOutcome struct {
	kind  int
	node  string
	until time.Time
}

// emptyStep has one node empty r's home through its target, for at most homeEmptyWindow, the step
// recorded first and the run's tag read just before the ask is sent.
func (x efsRun) emptyStep(ctx context.Context, r alloc.HomeRemoval, last string) (emptyOutcome, error) {
	stepCtx, cancel := context.WithTimeout(ctx, removalStepBound)
	defer cancel()

	at := x.now()

	if err := x.ledger.AttemptHomeRemoval(stepCtx, r.ID, r.Phase, r.Target, x.id, at.Add(removalStepFence)); err != nil {
		return emptyOutcome{}, fmt.Errorf("the removal moved, or this run no longer holds it, so nothing was sent: %w",
			err)
	}

	home, gone, err := x.homes.RemovalHome(stepCtx, agentauth.Owner{Org: r.Org, User: r.User}, r.ID, r.Target)

	switch {
	case err != nil:
		return emptyOutcome{}, fmt.Errorf("its access point %s could not be proved the owner's home: %w", r.Target,
			err)
	case gone:
		return emptyOutcome{}, errTargetGone
	case home.EFS == nil:
		return emptyOutcome{}, fmt.Errorf("access point %s was answered with no EFS home", r.Target)
	}

	// THE TAG, JUST BEFORE THE ASK IS SENT.
	if err := x.holds(stepCtx, r.Target); err != nil {
		return emptyOutcome{}, err
	}

	until := at.Add(homeEmptyWindow)

	reply, err := x.empty(stepCtx, HomeEmptyAsk{Removal: r.ID, Run: x.id, FileSystem: x.homes.FileSystem(),
		Home: *home.EFS, NotAfter: until, After: last})

	switch {
	case err != nil:
		return emptyOutcome{}, fmt.Errorf("%w; run the command again once %s has passed", err,
			at.Add(removalStepFence).UTC().Format(time.RFC3339))
	case reply.NotTaken:
		return emptyOutcome{kind: emptyNotTaken, node: reply.Node}, x.note(ctx, r.ID,
			fmt.Sprintf("node %s took nothing; the next node is asked", reply.Node))
	case reply.Answer == nil:
		return emptyOutcome{kind: emptyUnanswered, node: reply.Node, until: until}, x.note(ctx, r.ID,
			reply.Unanswered+"; the next node is asked once its window has passed")
	}

	answer := *reply.Answer

	switch answer.Outcome {
	case nodeapi.HomeEmptyDone:
	case nodeapi.HomeEmptyPartial:
		return emptyOutcome{kind: emptyPartial, node: reply.Node}, x.note(ctx, r.ID, fmt.Sprintf("node %s removed "+
			"%d entries of the home and has more to remove; this run goes on", reply.Node, answer.Removed))
	case nodeapi.HomeEmptyStuck:
		return emptyOutcome{}, fmt.Errorf("node %s removed %d entries of the home and found one it could not "+
			"remove, or one on another file system; nothing is deleted while the home holds it", reply.Node,
			answer.Removed)
	default:
		return emptyOutcome{}, fmt.Errorf("node %s answered an emptying billet does not define", reply.Node)
	}

	detail := fmt.Sprintf("node %s read the home back empty through access point %s (%d entries removed in its "+
		"last step); the access point is deleted next", reply.Node, r.Target, answer.Removed)

	record, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelRecord()

	// A RUN'S OWN PROOF, recorded where it moves the removal on and noted where it was emptied before.
	if r.Phase == alloc.HomeRemovalAdmitted {
		err = x.ledger.MarkHomeRemovalEmptied(record, r.ID, r.Target, x.id, detail)
	} else {
		err = x.ledger.NoteHomeRemovalOfRun(record, r.ID, x.id, detail)
	}

	if err != nil {
		return emptyOutcome{}, err
	}

	return emptyOutcome{kind: emptyDone, node: reply.Node}, nil
}

// deleteStep deletes r's target, the delete claimed first and sent only on a description carrying this
// run's tag, and answers whether it sent the delete, and errTargetGone once EFS answers the target gone
// by its id.
func (x efsRun) deleteStep(ctx context.Context, r alloc.HomeRemoval) (bool, error) {
	stepCtx, cancel := context.WithTimeout(ctx, removalStepBound)
	defer cancel()

	if err := x.ledger.ClaimHomeRemovalDeleting(stepCtx, r.ID, r.Target, x.id, x.now().Add(removalStepFence)); err != nil {
		return false, fmt.Errorf("the removal moved, or this run no longer holds it, so nothing was deleted: %w", err)
	}

	if err := x.holds(stepCtx, r.Target); err != nil {
		return false, err
	}

	gone, err := x.homes.DeleteHome(stepCtx, r.Target, x.authority)

	switch {
	case errors.Is(err, errRemovalNotHeld):
		return false, fmt.Errorf("access point %s no longer carries this run's authority, so nothing was deleted: %w",
			r.Target, err)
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
func (x efsRun) holds(ctx context.Context, target string) error {
	auth, other, err := x.homes.RemovalAuthority(ctx, target, x.authority)

	switch {
	case err != nil:
		return fmt.Errorf("whether access point %s still carries this run's authority could not be told, so nothing "+
			"more is done: %w", target, err)
	case auth == authorityHeld:
		return nil
	case auth == authorityGone:
		return errTargetGone
	case auth == authorityOther:
		return fmt.Errorf("access point %s carries another authority (%q): another run of this command, or an "+
			"abandon, took it, so this run does nothing more", target, other)
	case auth == authorityMissing:
		return fmt.Errorf("access point %s carries no removal's authority: an abandon took it off, so this run does "+
			"nothing more", target)
	default:
		return fmt.Errorf("what access point %s carries could not be told, so this run does nothing more", target)
	}
}

// gone is a removal whose access point EFS answers gone by its id, which this run did not delete. Only
// one whose delete it had claimed (deleting) is done: an earlier run's delete landed, its answer lost.
// One admitted was never emptied, and one emptied never claimed a delete, so whoever took the access
// point away, the files under it may remain, and its operator abandons it.
func (x efsRun) gone(ctx context.Context, r alloc.HomeRemoval) error {
	current, found, err := x.ledger.HomeRemoval(ctx, r.ID)

	switch {
	case err != nil:
		return err
	case !found || !current.Open:
		return nil
	case current.Phase != alloc.HomeRemovalDeleting:
		return fmt.Errorf("%w: access point %s is gone, and no delete of it is recorded on this removal",
			ErrHomeUnreachable, r.Target)
	}

	return x.finish(ctx, r, false)
}

// finish records r done by this run, its access point proved gone by id, deleted by this run or by an
// earlier one.
func (x efsRun) finish(ctx context.Context, r alloc.HomeRemoval, byThisRun bool) error {
	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	detail := fmt.Sprintf("the home was read back empty through the owner's own access point %s, and the access "+
		"point is deleted and proved gone by id; the home's empty directory is all that remains", r.Target)
	if !byThisRun {
		detail = fmt.Sprintf("the home was read back empty through the owner's own access point %s, and the access "+
			"point, whose delete this removal claimed, is proved gone by id", r.Target)
	}

	if err := x.ledger.FinishHomeRemovalOfRun(record, r.ID, r.Target, x.id, x.by, detail); err != nil {
		return fmt.Errorf("%w: %w", ErrHomeGoneUnrecorded, err)
	}

	return nil
}

// note records what this run said of removal id, which stays open, only while this run holds it.
func (x efsRun) note(ctx context.Context, id, detail string) error {
	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	return x.ledger.NoteHomeRemovalOfRun(record, id, x.id, detail)
}

// newRemovalRun is a run's own id: 128 random bits, in hex.
func newRemovalRun() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("make a run's id: %w", err)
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
	ClaimHomeRemovalRun(ctx context.Context, id, target, run string, until time.Time) error
	AbandonHomeRemovalHeld(ctx context.Context, id, by string, mark alloc.HomeRemovalMark) error
}

// abandonHold is how long an EFS removal's abandon claims it for: its untag, a step's whole window, its
// untag again and its own ledger writes, each bounded, with slack, so its final write lands while it
// still holds the removal.
const abandonHold = removalUntagBound + removalStepFence + removalUntagBound + 30*time.Second + abandonSlack

// abandonSlack is how much of an abandon's hold its untags and reads never reach, past which only its own
// final write, held by the ledger to the claim, runs.
const abandonSlack = 15 * time.Second

// AbandonHomeRemoval is `billet workspaces homes abandon`: an operator gives up open removal id, asked
// by by. An EFS removal's abandon waits out whatever step of a run may still run, by the removal's
// window, then takes any tag of its off its access point, read back, so a run still under way stops
// before its next step; then waits a step's whole window again on its own clock, so a step a ledger
// restored from before it has forgotten has ended too, and an untag still in flight lands before
// another removal of the owner can be admitted; and only then abandons it, refused again by the ledger
// where a run claimed it meanwhile. Where this control plane no longer reaches the file system the
// removal was admitted at, its operator takes the tag off by hand and says so (untaggedByHand);
// otherwise it is refused.
func AbandonHomeRemoval(ctx context.Context, cfg *config.Config, a *alloc.Allocator, id, by string,
	untaggedByHand bool,
) error {
	var homes efsRemovalRevoker

	if cfg.HomesBackend() == config.HomesEFS {
		// READ, NEVER MINTED (#2278): an abandon makes no identity a ledger was not bound to.
		deployment, err := homesDeployment(cfg.Server.IdentityDir, cfg.Server.DeploymentID)
		if err != nil {
			return err
		}

		h, err := NewEFSHomes(*cfg.Server.Workspaces.Homes.EFS, deployment, a)
		if err != nil {
			return err
		}

		homes = h
	}

	return abandonHomeRemoval(ctx, a, homes, id, by, untaggedByHand, time.Now, sleepCtx)
}

// ErrRemovalTagLeft is an EFS removal's abandon refused while this control plane reaches no access
// point of its file system: its operator takes the removal's tag off by hand, and says so.
var ErrRemovalTagLeft = errors.New("the removal's authority is on an access point this control plane " +
	"does not reach")

// abandonHomeRemoval is AbandonHomeRemoval over a ledger, homes and a wait a test replaces; homes is
// nil where the deployment's homes are not EFS.
func abandonHomeRemoval(ctx context.Context, a homeAbandonLedger, homes efsRemovalRevoker, id, by string,
	untaggedByHand bool, now func() time.Time, sleep func(context.Context, time.Duration) error,
) error {
	// WHO ABANDONS IT IS ONE THE TRAIL CAN RECORD, asked before anything is claimed or taken off.
	if err := alloc.CheckHomeRemovalOperator(by); err != nil {
		return fmt.Errorf("an abandonment names the operator: %w", err)
	}

	r, found, err := a.HomeRemoval(ctx, id)

	switch {
	case err != nil:
		return err
	case !found:
		return fmt.Errorf("%w: home removal %s is not recorded", alloc.ErrHomeRemovalRefused, id)
	case !r.Open:
		return fmt.Errorf("%w: home removal %s is not open", alloc.ErrHomeRemovalRefused, id)
	}

	// A RECORD THIS LEDGER NEVER WROTE IS ACTED ON NOT AT ALL, nothing taken off EFS for it.
	until, err := r.Window()

	switch {
	case err != nil:
		return err
	case until.After(now()):
		return fmt.Errorf("%w: a run of removal %s may still be running until %s; abandon it after",
			alloc.ErrHomeRemovalRefused, id, r.AttemptedUntil)
	}

	// ON BOTH BACKENDS THE ABANDON HOLDS THE REMOVAL, waits a step's whole window and abandons only while it
	// still holds it (#2274); only an EFS removal carries a tag to take off.
	efs := r.Backend == config.HomesEFS
	reaches := efs && homes != nil && homes.Where() == r.Place

	// THE HOLD, a context made before the claim and ending before it passes: every untag and read of the
	// abandon runs inside it, so none is sent once the claim it holds the removal by has passed.
	holdCtx, cancelHold := context.WithTimeout(ctx, abandonHold-abandonSlack)
	defer cancelHold()

	holdUntil := now().Add(abandonHold)

	// THE LAST INSTANT AN UNTAG MAY RUN TO, by the wall clock the ledger's window is on (Round(0) drops the
	// monotonic reading, which would otherwise be what a comparison of two readings of time.Now reads).
	untagStop := holdUntil.Add(-abandonSlack).Round(0)

	revoke := func() error {
		if !reaches {
			return nil
		}

		left := untagStop.Sub(now().Round(0))
		if left <= 0 || holdCtx.Err() != nil {
			return fmt.Errorf("%w: this abandon's claim of removal %s has no time left for an untag, so nothing more "+
				"is taken off and it is not abandoned; abandon it again", alloc.ErrHomeRemovalRefused, id)
		}

		untagCtx, cancel := context.WithTimeout(holdCtx, min(removalUntagBound, left))
		defer cancel()

		if err := homes.RevokeRemoval(untagCtx, r.Target, r.ID); err != nil {
			return fmt.Errorf("removal %s's authority could not be taken off access point %s, so it is not "+
				"abandoned, and this abandon holds it until its claim passes (%s); run the abandon again after: %w",
				id, r.Target, holdUntil.UTC().Format(time.RFC3339), err)
		}

		return nil
	}

	if efs && !reaches && !untaggedByHand {
		return fmt.Errorf("%w: removal %s may have tagged access point %s at %s, which this control plane no longer "+
			"reaches. Describe it there (aws efs describe-access-points --access-point-id %s), and only if its %s "+
			"tag's value begins %q, take that tag off (aws efs untag-resource --resource-id %s --tag-keys %s), "+
			"describe it again to see it gone, and run this again with --untagged-by-hand; a tag of another "+
			"removal's is left as it is, and one that cannot be read is not taken for none", ErrRemovalTagLeft, id, r.Target, r.Place,
			r.Target, efshome.TagRemoval, r.ID+".", r.Target, efshome.TagRemoval)
	}

	// THE ABANDON CLAIMS THE REMOVAL ITSELF, under an id of its own, for as long as it may take: no run
	// claims it meanwhile, no other abandon either, and a ledger put back to before this claim abandons
	// nothing at its end.
	suffix, err := newRemovalRun()
	if err != nil {
		return err
	}

	held := alloc.AbandonRunPrefix + suffix

	if err := a.ClaimHomeRemovalRun(holdCtx, id, r.Target, held, holdUntil); err != nil {
		return err
	}

	claimed, found, err := a.HomeRemoval(holdCtx, id)

	switch {
	case err != nil:
		return fmt.Errorf("removal %s could not be read once claimed, so it is not abandoned: %w", id, err)
	case !found || !claimed.Open || claimed.Run != held:
		return fmt.Errorf("%w: the abandon does not hold removal %s once it claimed it", alloc.ErrHomeRemovalRefused,
			id)
	}

	mark := alloc.HomeRemovalMark{Run: claimed.Run, AttemptedUntil: claimed.AttemptedUntil}

	if err := revoke(); err != nil {
		return err
	}

	// A STEP'S WHOLE WINDOW ON THIS CLOCK, whatever the ledger says: a restored row's window says nothing
	// of a step sent since the backup it came from.
	if err := sleep(holdCtx, removalStepFence); err != nil {
		if holdCtx.Err() != nil && ctx.Err() == nil {
			err = fmt.Errorf("%w: this abandon's claim ran out while it waited", alloc.ErrHomeRemovalRefused)
		}

		if efs {
			return fmt.Errorf("removal %s's authority is off its access point, and it was not abandoned; this "+
				"abandon holds it until %s, and the abandon run again after takes it: %w", id, mark.AttemptedUntil, err)
		}

		return fmt.Errorf("removal %s was not abandoned; this abandon holds it until %s, and the abandon run again "+
			"after takes it: %w", id, mark.AttemptedUntil, err)
	}

	// A TAG A RESTORED LEDGER FORGOT, sent before the abandon began, has landed by now: taken off again,
	// only while the abandon still holds the removal.
	again, found, err := a.HomeRemoval(holdCtx, id)

	switch {
	case err != nil:
		return fmt.Errorf("removal %s could not be read again, so it is not abandoned: %w", id, err)
	case !found || !again.Open:
		return fmt.Errorf("%w: home removal %s is no longer open", alloc.ErrHomeRemovalRefused, id)
	case again.Run != mark.Run || again.AttemptedUntil != mark.AttemptedUntil:
		return fmt.Errorf("%w: the abandon no longer holds removal %s (the ledger was put back to before its "+
			"claim), so nothing more is taken off and it is not abandoned; abandon it again",
			alloc.ErrHomeRemovalRefused, id)
	}

	// ITS CLAIM NOT YET PASSED, by this clock, or nothing more is taken off.
	if !untagStop.After(now().Round(0)) {
		return fmt.Errorf("%w: this abandon's claim of removal %s passed while it waited, so nothing more is taken off "+
			"and it is not abandoned; abandon it again", alloc.ErrHomeRemovalRefused, id)
	}

	if err := revoke(); err != nil {
		return err
	}

	return a.AbandonHomeRemovalHeld(ctx, id, by, mark)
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
