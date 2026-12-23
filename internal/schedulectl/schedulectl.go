// Package schedulectl is the control plane's schedule controller (#1321): it fires each
// schedule's due slot once, carries each run from firing to ended one bounded step a pass,
// and ends each run's workspace by its schedule's policy. Every decision is the ledger's,
// through internal/alloc, in a transaction of its own; every proof, read and request that
// leaves the process happens outside one. A controller stopped at any point leaves the
// ledger in a state its successor carries on from.
//
// What a guest says (its agent's state, its checkout's branch) decides only its own run's
// end; what GitHub says decides whether a run starts and which pull request it opened.
// Built only by internal/app.
package schedulectl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// Proofs prove a run's owner may still write to its repository, and choose its golden and
// network: workspacectl.Requests.ProveRun.
type Proofs interface {
	ProveRun(ctx context.Context, p workspacectl.RunProof) (alloc.ScheduledStart, error)
}

// Removals ask a workspace's removal and its suspend, each fenced on the compute its run was
// created on (#1426): workspacectl.Requests's RemoveOn and SuspendOn, refused with
// alloc.ErrWorkspaceMoved where the workspace no longer runs on it.
type Removals interface {
	RemoveOn(ctx context.Context, id, compute, by string, guarded bool) error
	SuspendOn(ctx context.Context, id, compute, by string) error
}

// Agent is what a workspace's agent is doing, as its guest reports it: Read false is a read
// nothing answered, which decides nothing. Session is whether its session is up (#1324),
// restarting or exited (#1391).
type Agent struct {
	Read                  bool
	Session, State, Event string
	At                    time.Time
	// Restarts is how many times its guest's supervisor has started it again (#1391), over the
	// whole run for a scheduled run's agent (#1464); Replaced says the attempt that runs replaced an
	// earlier one of its start, which ended as it began.
	Restarts int
	Replaced bool
	// FinishedAttempt is an attempt whose agent recorded the run finished before another attempt
	// replaced it, latched by its guest, and FinishedAt when (#1464).
	FinishedAttempt string
	FinishedAt      time.Time
	// StartRequest is the last start of the agent its owner asked (#1462), by its identity, and
	// StartOutcome what became of it.
	StartRequest, StartOutcome string
}

// ownerStarted says an owner's start of the agent started it, or it ended as it started (#1462):
// one refused, abandoned, still under way or untold is no start of it.
func ownerStarted(a Agent) bool {
	return a.StartRequest != "" && (a.StartOutcome == agentStartStarted || a.StartOutcome == agentStartEnded)
}

// What became of an owner's start, as its guest reports it (#1462).
const (
	agentStartStarted = "started"
	agentStartEnded   = "ended"
)

// AgentStates read a running workspace's agent, bounded, never an error.
type AgentStates interface {
	AgentState(ctx context.Context, ws workspace.Workspace) Agent
}

// Branches read the branch a running workspace's checkout is on, its guest's claim, and
// false when it could not be read.
type Branches interface {
	Branch(ctx context.Context, ws workspace.Workspace) (string, bool)
}

// PullRequest is what GitHub said of a run's branch: whether it is pushed (schedule.Pushed,
// NotPushed or Unknown) and the commit it points at, the newest pull request whose head it is,
// Number zero for none, and whether that one is open; and the repository's default branch.
type PullRequest struct {
	Pushed        string
	Head          string
	Number        int
	URL           string
	Open          bool
	DefaultBranch string
}

// PullRequests ask GitHub, through the workspaces App, about a branch of a repository by its
// id, and open a run's pull request (#1321). Could-not-tell is Pushed Unknown, or Told false,
// never an error that ends a run.
type PullRequests interface {
	Find(ctx context.Context, repository string, repositoryID int64, branch string) PullRequest
	Open(ctx context.Context, ask OpenAsk) Opened
	// StartOf is the commit ref names in the repository now, the default branch's head where ref
	// is empty (#1425).
	StartOf(ctx context.Context, repository string, repositoryID int64, ref string) Start
	// Compare is GitHub's comparison of head with from, both whole commits (#1425).
	Compare(ctx context.Context, repository string, repositoryID int64, from, head string) Compared
}

// Start is the commit a schedule's ref names on GitHub (#1425): Told false is could-not-tell, Err
// what could not be told, for the log alone.
type Start struct {
	Told   bool
	Commit string
	Err    error
}

// Compared is GitHub's comparison of a run's branch with the commit the run started from (#1425):
// Told false is could-not-tell; Status GitHub's word (ahead, identical, behind, diverged); Listed
// that Commits is every commit the branch adds.
type Compared struct {
	Told    bool
	Status  string
	Listed  bool
	Commits []CommitBy
}

// CommitBy is who made one commit a run's branch adds: the emails git recorded for its author and
// its committer, and the GitHub accounts GitHub maps them to, zero for none.
type CommitBy struct {
	AuthorEmail, CommitterEmail string
	AuthorID, CommitterID       int64
}

// Controller is the schedule controller.
type Controller struct {
	alloc *alloc.Allocator
	// dueAtOnce is how many due schedules a pass reads at once.
	dueAtOnce int
	proofs    Proofs
	removals  Removals
	agents    AgentStates
	branches  Branches
	prs       PullRequests
	// publishes read and push a finished run's branch through its guest (#1321).
	publishes Publishes
	settings  config.ScheduleSettings
	homes     bool
	log       *slog.Logger
	now       func() time.Time
	every     time.Duration
	// reads is when each running run's agent was last read, and asked when each refused
	// suspend was last asked again.
	reads, asked map[string]time.Time
	// publishAsked is when each run held in ending last had its publish asked (#1321), and
	// publishing each publish under way, carried out apart from the passes, since a push may
	// take minutes no other run's firing waits for. In memory: a successor asks again at once,
	// which costs one ask. publishers is every publish under way, which Run waits for.
	publishAsked map[string]time.Time
	publishing   map[string]*inflight
	// tooOld is each firing run whose last start found room only on hosts older than the
	// control plane (#1321), in memory: what its window's end is said as.
	tooOld map[string]bool
	// stale is each firing run whose last start found its golden one no host can restore any more
	// (#1678), so its window's passing says so.
	stale      map[string]bool
	publishers sync.WaitGroup
	// restarted is each running run whose agent this controller saw its guest's supervisor start
	// again (#1391): the empty record of an attempt after a restart says nothing of whether the
	// agent began the run, so it is never failed as one that did not start. In memory, as reads
	// is: a successor that missed the restart judges as before.
	restarted map[string]bool
}

// Option steers a controller, for internal/app and the harnesses.
type Option func(*Controller)

// WithClock sets the controller's clock.
func WithClock(now func() time.Time) Option { return func(c *Controller) { c.now = now } }

// WithInterval sets how often a pass runs.
func WithInterval(d time.Duration) Option { return func(c *Controller) { c.every = d } }

// WithPullRequests sets what asks GitHub about a run's branch, for a harness whose GitHub is
// reached otherwise than through the deployment's workspaces App.
func WithPullRequests(p PullRequests) Option { return func(c *Controller) { c.prs = p } }

// Deps are what a controller acts through.
type Deps struct {
	Alloc        *alloc.Allocator
	Proofs       Proofs
	Removals     Removals
	Agents       AgentStates
	Branches     Branches
	PullRequests PullRequests
	Publishes    Publishes
	// Settings are server.workspaces.schedules in force, and Homes whether the deployment
	// gives workspaces their owners' homes.
	Settings config.ScheduleSettings
	Homes    bool
	Log      *slog.Logger
}

// The controller's bounds.
const (
	// defaultInterval is how often a pass runs.
	defaultInterval = 10 * time.Second
	// dueAtOnce is how many due schedules a pass reads at once, and readPast how many reads of
	// them it goes on to past schedules whose firing failed (#1424).
	dueAtOnce = 100
	readPast  = 10
	// agentReadEvery is how often a running run's agent is read.
	agentReadEvery = 30 * time.Second
	// proveBound and githubBound bound a run's proof and its pull request's read.
	proveBound  = 20 * time.Second
	githubBound = 15 * time.Second
	// fireEvery is how long a pass carries runs before it fires due slots again, so slow
	// reads of some runs never make another schedule's slot miss its grace.
	fireEvery = 5 * time.Second
	// askAgainEvery is how often a suspend its host said it cannot carry out, and a removal
	// whose checkout could not be read, are asked again: a host's capability, and a guest's
	// answer, change with a restart, an upgrade or a moment.
	askAgainEvery = 10 * time.Minute
	// unreadFor bounds how long after its run's end a removal whose checkout could not be read
	// is asked again: each ask freezes a checkout its owner may be working in, so past it the
	// refusal is recorded, and a run that stops its agent suspends it.
	//
	// ONE REFUSED FOR ITS OWNER'S HOME IS ASKED ON, each homeAskAgainEvery (#1182): its storage
	// answering again is all it waits for, and its owner asked for the removal. It ends once its
	// owner uses the workspace or acts on it, and its schedule's cap counts it until then.
	unreadFor = time.Hour
	// homeAskAgainEvery is how often such a removal is asked once unreadFor has passed.
	homeAskAgainEvery = time.Hour
)

// New is a schedule controller over d.
func New(d Deps, opts ...Option) (*Controller, error) {
	if d.Alloc == nil || d.Proofs == nil || d.Removals == nil || d.Agents == nil || d.Branches == nil ||
		d.PullRequests == nil || d.Publishes == nil {
		return nil, errors.New("schedulectl: a controller needs the ledger, proofs, removals, agents, branches, " +
			"pull requests and publishes")
	}

	log := d.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	c := &Controller{alloc: d.Alloc, dueAtOnce: dueAtOnce, proofs: d.Proofs, removals: d.Removals, agents: d.Agents, branches: d.Branches,
		prs: d.PullRequests, publishes: d.Publishes, settings: d.Settings, homes: d.Homes, log: log, now: time.Now, every: defaultInterval,
		reads: map[string]time.Time{}, asked: map[string]time.Time{}, restarted: map[string]bool{},
		publishAsked: map[string]time.Time{}, publishing: map[string]*inflight{}, tooOld: map[string]bool{}, stale: map[string]bool{}}

	for _, opt := range opts {
		opt(c)
	}

	return c, nil
}

// Run passes until ctx ends: a background loop, which stops nothing else when a pass fails.
func (c *Controller) Run(ctx context.Context) {
	ticker := time.NewTicker(c.every)
	defer ticker.Stop()

	// EVERY PUBLISH UNDER WAY ENDS WITH ctx, and is joined before Run returns.
	defer c.publishers.Wait()

	for {
		if err := c.Pass(ctx); err != nil && ctx.Err() == nil {
			c.log.Warn("a schedules pass did not finish; the next carries on", "error", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Pass fires every due slot, carries every open run one step, and asks and observes every
// run's workspace's removal and suspend. A run's own trouble is logged and stops no other.
func (c *Controller) Pass(ctx context.Context) error {
	var troubles []error

	if _, err := c.fireDue(ctx); err != nil {
		troubles = append(troubles, err)
	}

	runs, err := c.alloc.OpenScheduleRuns(ctx)
	if err != nil {
		troubles = append(troubles, fmt.Errorf("schedulectl: read the open runs: %w", err))
	}

	fired := c.now()
	open := make(map[string]bool, len(runs))

	// RUNS FIRED WHILE OTHERS ARE CARRIED ARE CARRIED IN THIS PASS TOO, so a slow read of one
	// run never spends another's grace.
	for i := 0; i < len(runs); i++ {
		open[runs[i].ID] = true

		if c.now().Sub(fired) >= fireEvery {
			more, err := c.fireDue(ctx)
			if err != nil {
				troubles = append(troubles, err)
			}

			if len(more) > 0 {
				runs = append(runs[:i:i], append(more, runs[i:]...)...)
			}

			fired = c.now()
		}

		if err := c.carry(ctx, runs[i]); err != nil && !errors.Is(err, alloc.ErrFenced) {
			c.log.Warn("a scheduled run was not carried this pass", "run", runs[i].ID, "error", err)
		}
	}

	// ONLY OVER RUNS PROVED OPEN: a read that failed proves none closed.
	if err == nil {
		for id := range c.reads {
			if !open[id] {
				delete(c.reads, id)
			}
		}

		for id := range c.restarted {
			if !open[id] {
				delete(c.restarted, id)
			}
		}

		for id := range c.publishAsked {
			if !open[id] {
				delete(c.publishAsked, id)
			}
		}

		for id := range c.publishing {
			if !open[id] {
				c.dropPublish(id)
			}
		}

		for id := range c.tooOld {
			if !open[id] {
				delete(c.tooOld, id)
			}
		}

		for id := range c.stale {
			if !open[id] {
				delete(c.stale, id)
			}
		}
	}

	if err := c.carryRemovals(ctx); err != nil {
		troubles = append(troubles, err)
	}

	if err := c.carrySuspensions(ctx); err != nil {
		troubles = append(troubles, err)
	}

	return errors.Join(troubles...)
}

// firing is what a slot is fired by now.
func (c *Controller) firing() alloc.Firing {
	return alloc.Firing{Grace: c.settings.Grace, Homes: c.homes, Quotas: schedule.Quotas{
		Schedules: c.settings.MaxPerOwner, ConcurrentRuns: c.settings.ConcurrentRuns, RunsPerDay: c.settings.RunsPerDay,
	}}
}

// fireDue fires every schedule whose slot has come, and answers the runs it fired that are
// firing. A missed stretch is fired again at once, so the slot still within its grace after
// it is fired in the same breath.
//
// A SCHEDULE WHOSE FIRING FAILED IS READ PAST (#1424), never left at the head of the list for every
// pass: the list goes on after it, up to readPast reads, so one that fails every time starves no
// other. One the allocator found would fail every time it paused.
func (c *Controller) fireDue(ctx context.Context) ([]schedule.Run, error) {
	var (
		firing []schedule.Run
		after  alloc.DueSchedule
	)

	for range readPast {
		due, err := c.alloc.DueSchedules(ctx, c.now(), after, c.dueAtOnce)
		if err != nil {
			return firing, fmt.Errorf("schedulectl: read the due schedules: %w", err)
		}

		firing = append(firing, c.fireEach(ctx, due)...)

		if len(due) < c.dueAtOnce {
			break
		}

		after = due[len(due)-1]
	}

	return firing, nil
}

// fireEach fires each of due, and answers the runs it fired that are firing.
func (c *Controller) fireEach(ctx context.Context, due []alloc.DueSchedule) []schedule.Run {
	var firing []schedule.Run

	for i := range due {
		for {
			run, fired, err := c.alloc.FireSlot(ctx, due[i].ID, c.firing())
			if errors.Is(err, alloc.ErrScheduleUnreadable) {
				// PAUSED FOR GOOD by its firing, its row no longer read: said here, since no run of it
				// can be recorded.
				c.log.Error("a schedule whose record no longer reads was paused; an operator removes or repairs "+
					"it", "schedule", due[i].ID, "error", err)

				break
			}

			if err != nil {
				c.log.Warn("a schedule's slot was not fired; the next pass asks again", "schedule", due[i].ID,
					"error", err)

				break
			}

			if !fired {
				break
			}

			c.log.Info("a schedule's slot fired", "schedule", due[i].ID, "run", run.ID, "state", string(run.State),
				"outcome", string(run.Outcome), "reason", string(run.Reason))

			if run.State == schedule.RunFiring {
				firing = append(firing, run)
			}

			if run.Outcome != schedule.OutcomeMissed {
				break
			}
		}
	}

	return firing
}

// carry moves run one step.
func (c *Controller) carry(ctx context.Context, run schedule.Run) error {
	switch run.State {
	case schedule.RunFiring:
		return c.start(ctx, run)
	case schedule.RunStarting:
		return c.starting(ctx, run)
	case schedule.RunRunning:
		return c.running(ctx, run)
	case schedule.RunEnding:
		return c.ending(ctx, run)
	}

	return nil
}

// end moves run to ending with outcome and reason, which ending carries out next.
func (c *Controller) end(ctx context.Context, run schedule.Run, outcome schedule.Outcome,
	reason schedule.Reason,
) error {
	_, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
		r.State, r.Outcome, r.Reason = schedule.RunEnding, outcome, reason

		return nil
	})

	return err
}

// close moves run straight to ended. A run that never had a workspace gives back the day's
// run its quotas counted, since it started nothing.
func (c *Controller) close(ctx context.Context, run schedule.Run, outcome schedule.Outcome,
	reason schedule.Reason,
) error {
	_, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
		r.State, r.Outcome, r.Reason = schedule.RunEnded, outcome, reason

		if r.WorkspaceID == "" {
			r.Admitted = false
		}

		return nil
	})

	return err
}

// deadline is when a firing run may no longer start: its slot's grace, or a manual run's
// from when it was asked.
func (c *Controller) deadline(run schedule.Run) time.Time {
	if run.Manual {
		return run.CreatedAt.Add(c.settings.Grace)
	}

	return run.Slot.Add(c.settings.Grace)
}

// windowPassed is why a firing run's window passed: room only on hosts older than the control
// plane, where that is what this controller last saw hold it (#1321), else the window alone. A
// successor that did not see it says the window passed.
func (c *Controller) windowPassed(run schedule.Run) schedule.Reason {
	if c.tooOld[run.ID] {
		return schedule.ReasonNodeTooOld
	}

	if c.stale[run.ID] {
		return schedule.ReasonGoldenStale
	}

	return schedule.ReasonStartWindowPassed
}

// start proves a firing run's owner again and creates its workspace. Could-not-tell, and
// no room, hold it until its deadline has passed; a refusal ends it at once.
func (c *Controller) start(ctx context.Context, run schedule.Run) error {
	s, err := c.alloc.Schedule(ctx, run.ScheduleID)
	if err != nil {
		return err
	}

	deadline := c.deadline(run)

	switch {
	case s.Deleted():
		return c.close(ctx, run, schedule.OutcomeRefused, schedule.ReasonScheduleDeleted)
	case s.Paused():
		return c.close(ctx, run, schedule.OutcomeRefused, schedule.ReasonSchedulePaused)
	// A SCHEDULE SAVED IN THE DEFAULT MODE BEFORE IS NEVER RUN IN A MODE ITS OWNER DID NOT CHOOSE
	// (#1321): refused, saying to save it in another, before anything is proved or made.
	case s.PermissionMode == schedule.PermissionDefault:
		return c.close(ctx, run, schedule.OutcomeRefused, schedule.ReasonModeUnsaved)
	// A FIRING RUN PAST ITS GRACE NEVER STARTS LATE, a successor's included, and says so in the
	// words of what this controller last saw hold it (#1321).
	case c.now().After(deadline):
		return c.close(ctx, run, schedule.OutcomeFailed, c.windowPassed(run))
	}

	proveCtx, cancel := context.WithTimeout(ctx, proveBound)
	start, err := c.proofs.ProveRun(proveCtx, workspacectl.RunProof{Owner: s.Owner, Organisation: s.Organisation,
		Repository: s.Repository, OwnerID: s.OwnerID, OrganisationID: s.OrganisationID, RepositoryID: s.RepositoryID,
		GoldenID: s.GoldenID})

	cancel()

	if refusal := proofRefusal(err); refusal != "" {
		// A REFUSAL IS OF THE REVISION PROVED: one the owner edited meanwhile is proved again.
		if again, rerr := c.alloc.Schedule(ctx, s.ID); rerr != nil || again.Epoch != s.Epoch {
			return rerr
		}

		outcome := schedule.OutcomeRefused
		if refusal == schedule.ReasonNoGolden || refusal == schedule.ReasonGoldenTooOld {
			outcome = schedule.OutcomeFailed
		}

		return c.close(ctx, run, outcome, refusal)
	}

	if err != nil {
		// COULD-NOT-TELL HOLDS THE RUN FIRING, never refuses it: the next pass asks again,
		// until its deadline has passed.
		c.log.Info("a scheduled run's owner could not be proved now; asked again next pass", "run", run.ID,
			"error", err)

		return nil
	}

	// THE COMMIT ITS REF NAMES NOW (#1425), which its branch must hold and add to before billet
	// publishes it: GitHub's word, and could-not-tell holds the run, asked again next pass until
	// its deadline, as its proof's does.
	startCtx, cancelStart := context.WithTimeout(ctx, githubBound)
	from := c.prs.StartOf(startCtx, s.Repository, s.RepositoryID, s.Ref)

	cancelStart()

	if !from.Told {
		c.log.Info("the commit a scheduled run starts from could not be read now; asked again next pass", "run",
			run.ID, "error", from.Err)

		return nil
	}

	start.StartCommit = from.Commit

	// THE PROOF IS OF THIS REVISION OF THE SCHEDULE, and the start refuses another, so an
	// edit between the two is proved again rather than started from both.
	start.CreatedBy, start.ScheduleEpoch, start.Deadline = "schedule:"+s.ID, s.Epoch, deadline

	_, ws, err := c.alloc.StartRun(ctx, run.ID, run.Epoch, start)

	switch {
	case errors.Is(err, alloc.ErrOwnerCap):
		return c.close(ctx, run, schedule.OutcomeRefused, schedule.ReasonWorkspaceCap)
	case errors.Is(err, alloc.ErrStorageCap):
		return c.close(ctx, run, schedule.OutcomeRefused, schedule.ReasonStorageCap)
	case errors.Is(err, alloc.ErrStartWindowPassed):
		return c.close(ctx, run, schedule.OutcomeFailed, c.windowPassed(run))
	case errors.Is(err, alloc.ErrScheduleChanged):
		c.log.Info("a scheduled run's schedule changed since it was proved; proved again next pass", "run", run.ID)

		return nil
	case errors.Is(err, alloc.ErrScheduleStopped):
		// WHAT THE LEDGER SAW IS RECORDED NOW, never forgotten by a resume before the next pass.
		reason := schedule.ReasonSchedulePaused
		if again, rerr := c.alloc.Schedule(ctx, s.ID); rerr == nil && again.Deleted() {
			reason = schedule.ReasonScheduleDeleted
		}

		return c.close(ctx, run, schedule.OutcomeRefused, reason)
	case errors.Is(err, alloc.ErrGoldenStale):
		delete(c.tooOld, run.ID)
		c.stale[run.ID] = true
		c.log.Warn("a scheduled run's workspace is from a golden no host can restore any more (#1678); rebuild "+
			"it; asked again next pass", "run", run.ID)

		return nil
	case errors.Is(err, alloc.ErrNodeTooOld):
		delete(c.stale, run.ID)
		c.tooOld[run.ID] = true
		c.log.Warn("a scheduled run's workspace has room only on hosts older than the control plane; upgrade "+
			"them; asked again next pass", "run", run.ID)

		return nil
	case errors.Is(err, alloc.ErrNoCapacity):
		delete(c.tooOld, run.ID)
		delete(c.stale, run.ID)
		c.log.Info("no room for a scheduled run's workspace now; asked again next pass", "run", run.ID)

		return nil
	case errors.Is(err, alloc.ErrFenced):
		return err
	case errors.Is(err, alloc.ErrWorkspaceRefused), errors.Is(err, alloc.ErrScheduleRefused):
		c.log.Warn("a scheduled run's workspace was refused", "run", run.ID, "error", err)

		return c.close(ctx, run, schedule.OutcomeFailed, schedule.ReasonWorkspaceFailed)
	case err != nil:
		return err
	}

	c.log.Info("a scheduled run's workspace was created", "run", run.ID, "workspace", ws.ID, "name", ws.Name)

	return nil
}

// proofRefusal is the reason a run's proof refused it, empty for none or for could-not-tell.
func proofRefusal(err error) schedule.Reason {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, workspacectl.ErrRefusedByGitHub), errors.Is(err, workspacectl.ErrOwnerChanged):
		return schedule.ReasonNoWriteAccess
	case errors.Is(err, workspacectl.ErrNoGolden):
		return schedule.ReasonNoGolden
	case errors.Is(err, workspacectl.ErrGoldenTooOld):
		return schedule.ReasonGoldenTooOld
	case errors.Is(err, workspacectl.ErrGoldenNetworkWider):
		return schedule.ReasonGoldenNetwork
	}

	return ""
}

// ownersAct says the workspace is no longer the run's to carry: its owner suspended or
// removed it, or resumed it onto a compute other than the one it was created on. A workspace
// that holds no compute now (one recovering) is not, by that alone, its owner's act.
func ownersAct(run schedule.Run, ws workspace.Workspace) bool {
	switch ws.State {
	case workspace.StateSuspending, workspace.StateSuspended, workspace.StateDestroying, workspace.StateDestroyed:
		return true
	}

	return run.ComputeID != "" && ws.CurrentCompute != "" && ws.CurrentCompute != run.ComputeID
}

// startRefused says whether run's compute was refused, a start that never ran, an error where it
// could not be read.
func (c *Controller) startRefused(ctx context.Context, run schedule.Run) (bool, error) {
	cmp, err := c.alloc.WorkspaceCompute(ctx, run.ComputeID)
	if err != nil {
		return false, err
	}

	return cmp.Phase == workspace.PhaseRefused, nil
}

// endedByBillet says a workspace being removed was ended by billet, not its owner: a start
// that never ran, which the ledger records with why.
func endedByBillet(ws workspace.Workspace) bool {
	return (ws.State == workspace.StateDestroying || ws.State == workspace.StateDestroyed) && ws.Recovery != ""
}

// starting moves a run to running once its workspace is proved running on the compute it was
// created on. Its workspace failed fails it, and its owner's act ends it; past its start bound
// or its time limit it fails, and its workspace's guarded removal is asked once it runs: a
// workspace whose start was never proved may have run its agent, so nothing removes it
// without its guard.
func (c *Controller) starting(ctx context.Context, run schedule.Run) error {
	ws, err := c.alloc.Workspace(ctx, run.WorkspaceID)
	if err != nil {
		return err
	}

	now := c.now()

	// A GOLDEN OR A HOST TOO OLD FOR A SCHEDULED RUN (#1321), as the plane recorded it on the
	// run's compute in its own words: nothing of the task ran, and the run says what to do.
	if run.ComputeID != "" && ws.CurrentCompute != run.ComputeID {
		if cmp, err := c.alloc.WorkspaceCompute(ctx, run.ComputeID); err == nil {
			switch cmp.Detail {
			case workspace.GoldenTooOldDetail:
				return c.close(ctx, run, schedule.OutcomeFailed, schedule.ReasonGoldenTooOld)
			case workspace.NodeTooOldDetail:
				return c.close(ctx, run, schedule.OutcomeFailed, schedule.ReasonNodeTooOld)
			case workspace.ModeUnsavedDetail:
				return c.close(ctx, run, schedule.OutcomeRefused, schedule.ReasonModeUnsaved)
			}
		}
	}

	switch {
	case ws.State == workspace.StateFailed, endedByBillet(ws):
		return c.close(ctx, run, schedule.OutcomeFailed, schedule.ReasonWorkspaceFailed)
	case ownersAct(run, ws):
		return c.close(ctx, run, schedule.OutcomeEndedEarly, "")
	case ws.State == workspace.StateRunning:
		// RUNNING ON THE COMPUTE IT WAS CREATED ON, which ownersAct has just proved.
		_, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
			r.State, r.StartedAt = schedule.RunRunning, now

			return nil
		})

		return err
	case now.After(run.StartBy), now.Sub(run.LaunchedAt) > run.TimeLimit:
		_, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
			r.State, r.Outcome, r.Reason = schedule.RunEnded, schedule.OutcomeFailed, schedule.ReasonStartTimeout
			r.RemoveAfter = now

			return nil
		})

		return err
	}

	return nil
}

// running reads a running run's agent and ends the run on its guest's finished, its time
// limit, its owner's act, its workspace failing, or an agent its guest answered had done
// nothing by the end of its window.
func (c *Controller) running(ctx context.Context, run schedule.Run) error {
	ws, err := c.alloc.Workspace(ctx, run.WorkspaceID)
	if err != nil {
		return err
	}

	now := c.now()

	switch {
	case ws.State == workspace.StateFailed:
		return c.close(ctx, run, schedule.OutcomeFailed, schedule.ReasonWorkspaceFailed)
	case ownersAct(run, ws):
		// ITS OWNER'S ACT, which the policy never undoes.
		return c.close(ctx, run, schedule.OutcomeEndedEarly, "")
	case now.Sub(run.LaunchedAt) > run.TimeLimit:
		return c.end(ctx, run, schedule.OutcomeTimedOut, "")
	case ws.State != workspace.StateRunning:
		// RECOVERING OR RESUMING: held, its time limit still counting.
		return nil
	}

	late := now.Sub(run.StartedAt) > schedule.AgentStartWindow && !run.TookPrompt()

	if !c.readDue(run.ID, now) {
		return nil
	}

	c.reads[run.ID] = now
	agent := c.agents.AgentState(ctx, ws)

	// WHAT ITS RECORD SAYS OF ITS AGENT STARTED AGAIN (#1464), kept before anything is judged: the
	// most restarts its guest's supervisor was seen to count, and each start its owner asked, counted
	// once by its identity, so a controller that takes over never counts one twice.
	if agent.Read && (agent.Restarts > run.AgentRestarts ||
		ownerStarted(agent) && agent.StartRequest != run.AgentOwnerStartRequest) {
		moved, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
			r.AgentRestarts = max(r.AgentRestarts, agent.Restarts)

			if ownerStarted(agent) && agent.StartRequest != r.AgentOwnerStartRequest {
				r.AgentOwnerStarts++
				r.AgentOwnerStartRequest = agent.StartRequest
			}

			return nil
		})
		if err != nil {
			delete(c.reads, run.ID)

			return err
		}

		run = moved
	}

	// AN AGENT THAT EXITED FOR GOOD (#1391), as its guest's supervisor says: by its own
	// choice, its stop, or a crash past its restarts. Nothing will finish this run, which ends
	// failed unless its agent recorded it finished; a deliberate exit too, since the guest's
	// word buys no kinder outcome than a run that did not finish.
	exited := agent.Read && agent.Session == agentSessionExited

	// AN AGENT STARTED AGAIN, as its guest says whenever it is asked, never only while it waits: by its
	// supervisor, or by its start's own fallback, whose attempt replaced the one that began (#1464).
	if agent.Read && (agent.Session == agentSessionRestarting || agent.Restarts > 0 || agent.Replaced) {
		c.restarted[run.ID] = true
	}

	// A FINISH ITS GUEST LATCHED BEFORE ITS AGENT WAS STARTED AGAIN (#1464) ends the run as any
	// finished does, once, whatever the attempt that runs now has recorded: a finish, a crash and a
	// restart between two reads is never lost.
	// THE ATTEMPT'S OWN FINISHED IS RECORDED AS ITS HOOKS RECORDED IT, below, its event and time kept.
	if agent.Read && agent.FinishedAttempt != "" && agent.State != agentFinished {
		_, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
			r.AgentState, r.AgentEvent, r.AgentAt, r.AgentSeenAt = agentFinished, "", agent.FinishedAt, now
			r.State, r.Outcome = schedule.RunEnding, schedule.OutcomeFinished

			return nil
		})
		if err != nil {
			delete(c.reads, run.ID)
		}

		return err
	}

	// AN AGENT ITS SUPERVISOR IS STARTING AGAIN holds the run, unless the agent that ended had
	// finished it, which ends the run as any finished does, once: its new attempt has recorded
	// nothing yet, which is never an agent that did not start.
	if agent.Read && agent.Session == agentSessionRestarting && agent.State != agentFinished {
		return nil
	}

	if agent.Read && recorded(agent.State) {
		// ONLY WHAT ITS AGENT RECORDED DOING IS KEPT: a later read that recorded nothing never
		// clears what was seen. The guest's finished ends this run, in the same write that
		// records it, and so does its exit.
		_, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
			r.AgentState, r.AgentEvent, r.AgentAt, r.AgentSeenAt = agent.State, agent.Event, agent.At, now

			switch {
			case agent.State == agentFinished:
				r.State, r.Outcome = schedule.RunEnding, schedule.OutcomeFinished
			case exited:
				r.State, r.Outcome, r.Reason = schedule.RunEnding, schedule.OutcomeFailed, schedule.ReasonAgentExited
			}

			return nil
		})
		if err != nil {
			delete(c.reads, run.ID)
		}

		return err
	}

	// ONE WHOSE LAST RECORD ITS GUEST COULD NOT READ may have finished: held, its time limit
	// still counting.
	if exited && agent.State != agentUnknown {
		return c.end(ctx, run, schedule.OutcomeFailed, schedule.ReasonAgentExited)
	}

	// AN AGENT ITS GUEST ANSWERED HAD RECORDED NOTHING (none) by the end of its window has not
	// started; one nothing answered for, or whose record its guest could not read (unknown),
	// is held, its time limit still counting. Both times are the plane's, never the guest's
	// clock against the plane's.
	if late && agent.Read && agent.State == agentNone && !exited && !c.restarted[run.ID] {
		return c.end(ctx, run, schedule.OutcomeFailed, schedule.ReasonAgentNotStarted)
	}

	return nil
}

// What a guest's agent's session is, as #1324's read names it, beside up, down and unknown:
// started again after an unexpected end, or exited for good (#1391).
const (
	agentSessionRestarting = "restarting"
	agentSessionExited     = "exited"
)

// What a guest's agent recorded doing, as #1324's read names it.
const (
	agentNone     = "none"
	agentWorking  = "working"
	agentWaiting  = "waiting"
	agentFinished = "finished"
	agentUnknown  = "unknown"
)

// recorded says state is something the agent's hooks recorded it doing.
func recorded(state string) bool {
	return state == agentWorking || state == agentWaiting || state == agentFinished
}

// readDue says run's agent is due a read: at most once each agentReadEvery, in memory, since
// a successor reading again costs one read.
func (c *Controller) readDue(id string, now time.Time) bool {
	last, ok := c.reads[id]

	return !ok || now.Sub(last) >= agentReadEvery
}

// ending records what a run left (its branch, its guest's claim, and its pull request,
// GitHub's word) and what its end asks of its workspace, in one write before anything is
// asked: its removal due by its policy, and, for a run billet ended before its agent finished whose workspace
// stays, its suspend, which stops its agent and keeps what it did. carryRemovals and
// carrySuspensions carry them out, so an error or a failover between the two loses neither.
//
// A FINISHED RUN'S BRANCH IS PUBLISHED FIRST (#1321): pushed and its pull request opened by
// billet, its workspace still running for it, apart from the passes. A publish GitHub or the
// guest cannot answer holds the run in ending, begun again at most each publishEvery, until
// publishFor has passed since it began, when it is recorded unread and the run ends. An answer
// already in is recorded whatever became of the workspace since; one still under way when its
// workspace stopped is ended, and the run recorded unread, since a push may have landed.
func (c *Controller) ending(ctx context.Context, run schedule.Run) error {
	s, err := c.alloc.Schedule(ctx, run.ScheduleID)
	if err != nil {
		return err
	}

	ws, err := c.alloc.Workspace(ctx, run.WorkspaceID)
	if err != nil && !errors.Is(err, alloc.ErrWorkspaceNotFound) {
		return err
	}

	running := err == nil && ws.State == workspace.StateRunning && !ownersAct(run, ws)
	finished := running && run.Outcome == schedule.OutcomeFinished

	var (
		branch string
		read   bool
		pr     PullRequest
		pub    published
	)

	f, under := c.publishing[run.ID]
	answered := under && f.answered()

	switch {
	case answered && f.pub.decided:
		// AN ANSWER ALREADY IN IS RECORDED, its workspace stopped since or not: a pull request
		// GitHub opened for billet is billet's. It is let go only once it is written.
		branch, read, pub = f.branch, f.read, f.pub
		pr = PullRequest{Pushed: pub.pushed, Number: pub.number, URL: pub.url}
	case finished:
		past := !run.PublishSince.IsZero() && c.now().Sub(run.PublishSince) >= publishFor

		switch {
		case under && !answered:
			return nil
		case under:
			branch, read = f.branch, f.read
			c.dropPublish(run.ID)

			if !past {
				return nil
			}
		case !past:
			return c.startPublish(ctx, run, s, ws)
		}

		pub = published{decided: true, publish: schedule.PublishUnread}
	case running:
		if branch, read = c.branches.Branch(ctx, ws); read && branch != "" {
			pr = c.find(ctx, s, branch)
		}
	case run.Outcome == schedule.OutcomeFinished && (under || !run.PublishSince.IsZero()):
		// A PUBLISH BEGUN AND NEVER ANSWERED, its workspace gone or stopped meanwhile: a push
		// may have landed, so it is unread, never one billet did not try.
		pub = published{decided: true, publish: schedule.PublishUnread}
	}

	if !read {
		branch = ""
	}

	now := c.now()

	_, err = c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
		r.State, r.Branch, r.BranchPushed, r.PRNumber, r.PRURL = schedule.RunEnded, branch, pr.Pushed, pr.Number, pr.URL
		r.Publish, r.PublishDetail, r.PRBy = pub.publish, pub.detail, pub.by
		r.EndedAt = now

		switch {
		case !running:
			if r.End != schedule.EndKeep {
				r.Removal = schedule.RemovalUnread
			}
		case r.End == schedule.EndDestroy:
			r.RemoveAfter = now
		case r.End == schedule.EndKeepHours:
			r.RemoveAfter = now.Add(time.Duration(r.KeepHours) * time.Hour)
		}

		// A RUN BILLET ENDED BEFORE ITS AGENT FINISHED STOPS ITS AGENT: a workspace its policy
		// keeps is suspended; one it removes is suspended only if its removal is refused.
		if running && stopsItsAgent(r.Outcome) && r.End != schedule.EndDestroy {
			r.Suspension = schedule.SuspensionDue
		}

		return nil
	})
	if err == nil {
		c.dropPublish(run.ID)
	}

	return err
}

// inflight is one run's publish carried out apart from the passes: done is closed once branch,
// read and pub say what it came to, and cancel ends it.
type inflight struct {
	done   chan struct{}
	cancel context.CancelFunc
	branch string
	read   bool
	pub    published
}

// answered says the publish has said what it came to.
func (f *inflight) answered() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

// dropPublish lets a run's publish go, ending it if it is still under way.
func (c *Controller) dropPublish(id string) {
	if f, ok := c.publishing[id]; ok {
		f.cancel()
		delete(c.publishing, id)
	}
}

// startPublish begins a finished run's publish apart from the pass, at most each publishEvery
// while it is held, each attempt within publishAttempt. When the first began is recorded before
// it begins, since that bounds how long the run is held and says a push may have landed.
func (c *Controller) startPublish(ctx context.Context, run schedule.Run, s schedule.Schedule,
	ws workspace.Workspace,
) error {
	now := c.now()
	if last, ok := c.publishAsked[run.ID]; ok && now.Sub(last) < publishEvery {
		return nil
	}

	if run.PublishSince.IsZero() {
		if _, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
			r.PublishSince = now

			return nil
		}); err != nil {
			return err
		}
	}

	c.publishAsked[run.ID] = now

	attempt, cancel := context.WithTimeout(ctx, publishAttempt)
	f := &inflight{done: make(chan struct{}), cancel: cancel}
	c.publishing[run.ID] = f
	c.publishers.Add(1)

	go func() {
		defer c.publishers.Done()
		defer close(f.done)
		defer cancel()

		f.branch, f.read = c.branches.Branch(attempt, ws)
		f.pub = undecided

		if f.read {
			f.pub = c.publish(attempt, run, s, ws, f.branch)
		}
	}()

	return nil
}

// carryRemovals asks the guarded removal of every run's workspace whose removal is due, and
// records what became of every removal asked.
func (c *Controller) carryRemovals(ctx context.Context) error {
	var troubles []error

	due, err := c.alloc.DueScheduleRemovals(ctx, c.now())
	if err != nil {
		troubles = append(troubles, fmt.Errorf("schedulectl: read the due removals: %w", err))
	}

	for i := range due {
		c.carryRemoval(ctx, due[i])
	}

	asked, err := c.alloc.AskedScheduleRemovals(ctx)
	if err != nil {
		troubles = append(troubles, fmt.Errorf("schedulectl: read the removals asked: %w", err))
	}

	for i := range asked {
		c.observeRemoval(ctx, asked[i])
	}

	return errors.Join(troubles...)
}

// carryRemoval asks one due removal, once. A removal this schedule already asked, or one the
// workspace already refused, is recorded as it stands, never asked again over the refusal; a
// workspace no longer the run's, or no longer running, is recorded unread and left to its
// owner; one still being created, or carrying a request of its owner's, waits, since an ended
// run holds no quota and waiting costs a read; a request the ledger refuses now is asked
// again next pass.
func (c *Controller) carryRemoval(ctx context.Context, run schedule.Run) {
	ws, err := c.alloc.Workspace(ctx, run.WorkspaceID)
	if err != nil && !errors.Is(err, alloc.ErrWorkspaceNotFound) {
		c.log.Warn("a scheduled run's workspace could not be read", "run", run.ID, "error", err)

		return
	}

	by := "schedule:" + run.ScheduleID

	var (
		removal schedule.Removal
		detail  string
	)

	switch {
	case errors.Is(err, alloc.ErrWorkspaceNotFound), ws.State == workspace.StateDestroyed:
		removal = schedule.RemovalRemoved
	case ws.Request == workspace.RequestDestroy && ws.RequestedBy == by:
		// ASKED, AND ITS RECORD LOST: why it was refused before stays beside it, as below.
		if removal = schedule.RemovalRequested; keptForHome(run) {
			detail = run.RemovalDetail
		}
	case ws.RemovalRefusal != "" && definite(ws.RemovalRefusal):
		removal, detail = schedule.RemovalRefused, string(ws.RemovalRefusal)
	case ws.State == workspace.StateSuspended && run.Suspension != "":
		// THE WORKSPACE SUSPENDED ONCE THE RUN'S END STOPPED ITS AGENT IS KEPT FOR ITS OWNER (#1429),
		// never resumed to be removed, since that would start its agent again; its schedule's cap
		// counts it, and why an earlier removal could not read its checkout is kept beside it.
		removal, detail = schedule.RemovalKept, run.RemovalDetail
	case keptForHome(run) && usedSince(ws, run.EndedAt):
		// ITS OWNER HAS USED IT SINCE: theirs now, and never asked again.
		removal, detail = schedule.RemovalKept, run.RemovalDetail
	case run.RemovalDetail != "" && !keptForHome(run) && c.now().Sub(run.EndedAt) >= unreadFor:
		// A RETRY OF AN UNREAD REFUSAL PAST ITS HOUR IS NEVER ASKED: the refusal is recorded.
		removal, detail = schedule.RemovalRefused, run.RemovalDetail
	case run.ComputeID != "" && ws.CurrentCompute != "" && ws.CurrentCompute != run.ComputeID:
		// ITS OWNER RESUMED IT ONTO ANOTHER COMPUTE, whatever is under way there now.
		removal = schedule.RemovalUnread
	case ws.State == workspace.StateSuspending, ws.State == workspace.StateResuming:
		// UNDER WAY ON THE RUN'S COMPUTE, whoever asked it: decided from what it leaves.
		return
	case ws.State == workspace.StateDestroying && endedByBillet(ws):
		// BILLET IS DESTROYING A START OF THE RUN'S THAT NEVER RAN (#1431): recorded removed once it
		// is, or unread past unreadFor, since its storage's settling may wait on a host. An owner's
		// removal of a workspace a recovery left its reason on is not, which the run's compute tells,
		// refused only where its start never ran; could-not-tell waits.
		refused, err := c.startRefused(ctx, run)
		if err != nil || refused && c.now().Sub(run.EndedAt) < unreadFor {
			return
		}

		removal = schedule.RemovalUnread
	case ownersAct(run, ws):
		removal = schedule.RemovalUnread
	case ws.State == workspace.StateCreating, ws.State == workspace.StateRunning && ws.Request != workspace.RequestNone:
		return
	case ws.State != workspace.StateRunning:
		removal = schedule.RemovalUnread
	default:
		err := c.removals.RemoveOn(ctx, ws.ID, run.ComputeID, by, true)

		switch {
		case errors.Is(err, alloc.ErrWorkspaceMoved):
			// NO LONGER ON THE RUN'S COMPUTE since it was read (#1426), suspended, recovering or
			// resumed onto another: as above.
			removal = schedule.RemovalUnread
		case err != nil:
			c.log.Info("a scheduled run's workspace's removal was not asked now; asked again next pass", "run", run.ID,
				"error", err)

			return
		default:
			// ASKED AGAIN FOR ITS HOME, its refusal stays beside it, by which its schedule's cap counts it.
			if removal = schedule.RemovalRequested; keptForHome(run) {
				detail = run.RemovalDetail
			}
		}
	}

	c.recordRemoval(ctx, run, removal, detail)
}

// observeRemoval records a removal's end once the ledger proves it: the workspace destroyed,
// or its guarded removal refused, with why, or the workspace no longer able to carry it out.
func (c *Controller) observeRemoval(ctx context.Context, run schedule.Run) {
	ws, err := c.alloc.Workspace(ctx, run.WorkspaceID)

	var (
		removal schedule.Removal
		detail  string
	)

	switch {
	case errors.Is(err, alloc.ErrWorkspaceNotFound), err == nil && ws.State == workspace.StateDestroyed:
		removal = schedule.RemovalRemoved
	case err != nil:
		return
	case keptForHome(run) && ws.GuardedRemoval() && ws.RequestedBy == "schedule:"+run.ScheduleID &&
		usedSince(ws, run.EndedAt):
		// ITS OWNER TOOK IT OVER WHILE ITS REMOVAL WAITED FOR THE HOME: withdrawn, or the home's
		// storage answering now would remove it under them. A removal under way is past this.
		if err := c.alloc.WithdrawRemoval(ctx, ws.ID, ws.Epoch); err != nil {
			c.log.Info("a scheduled run's removal was not withdrawn now", "run", run.ID, "error", err)

			return
		}

		removal, detail = schedule.RemovalKept, run.RemovalDetail
	case ws.RemovalRefusal.OfHome() && usedSince(ws, run.EndedAt):
		removal, detail = schedule.RemovalKept, string(ws.RemovalRefusal)
	case ws.RemovalRefusal != "" && !definite(ws.RemovalRefusal) &&
		(ws.RemovalRefusal.OfHome() || c.now().Sub(run.EndedAt) < unreadFor):
		// ITS CHECKOUT COULD NOT BE READ, OR ITS HOME NOT WRITTEN BACK: could-not-tell, asked again
		// once askAgainEvery has passed, never recorded as a refusal.
		again := askAgainEvery
		if c.now().Sub(run.EndedAt) >= unreadFor {
			again = homeAskAgainEvery
		}

		// AND A RUN BILLET ENDED BEFORE ITS AGENT FINISHED STOPS ITS AGENT MEANWHILE, in the
		// same write: the guest may have started it again to settle the removal.
		if _, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
			r.Removal, r.RemovalDetail, r.RemoveAfter = "", string(ws.RemovalRefusal), c.now().Add(again)

			if stopsItsAgent(r.Outcome) && r.Suspension == "" {
				r.Suspension = schedule.SuspensionDue
			}

			return nil
		}); err != nil && !errors.Is(err, alloc.ErrFenced) {
			c.log.Warn("a scheduled run's unread removal was not recorded", "run", run.ID, "error", err)
		}

		return
	case ws.RemovalRefusal != "":
		removal, detail = schedule.RemovalRefused, string(ws.RemovalRefusal)
	case ws.State == workspace.StateNeedsRecovery, ws.State == workspace.StateFailed:
		removal = schedule.RemovalUnread
	default:
		return
	}

	c.recordRemoval(ctx, run, removal, detail)
}

// recordRemoval records what became of run's removal, and, for a run its time limit ended
// whose removal was refused, its workspace's suspend due in the same write.
func (c *Controller) recordRemoval(ctx context.Context, run schedule.Run, removal schedule.Removal, detail string) {
	if _, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
		r.Removal, r.RemovalDetail = removal, detail

		if removal == schedule.RemovalRefused && stopsItsAgent(r.Outcome) && r.Suspension == "" {
			r.Suspension = schedule.SuspensionDue
		}

		return nil
	}); err != nil && !errors.Is(err, alloc.ErrFenced) {
		c.log.Warn("a scheduled run's removal was not recorded", "run", run.ID, "error", err)
	}
}

// stopsItsAgent says a run that ended so may have left its agent running: every end billet
// made before the agent finished.
func stopsItsAgent(o schedule.Outcome) bool {
	return o == schedule.OutcomeTimedOut || o == schedule.OutcomeFailed
}

// keptForHome says run's workspace runs on because its removal was refused for its owner's home.
func keptForHome(run schedule.Run) bool { return workspace.RemovalRefusal(run.RemovalDetail).OfHome() }

// usedSince says ws was last seen used after at: a terminal, a preview or its agent's start.
func usedSince(ws workspace.Workspace, at time.Time) bool {
	used, err := time.Parse(time.RFC3339Nano, ws.LastActivityAt)

	return err == nil && used.After(at)
}

// definite says a guarded removal's refusal is its guest's answer that the checkout holds
// work that is nowhere else; every other refusal is a checkout that could not be read.
func definite(r workspace.RemovalRefusal) bool {
	return strings.HasPrefix(string(r), string(workspace.RemovalUnsaved))
}

// carrySuspensions carries every open suspend, deciding from the workspace alone: one
// suspended, being or been removed, failed, recovering, or running on another compute is
// done, whoever stopped it; one whose suspend or resume is under way, or that carries a
// request, waits; one running with none is asked, again if a suspend asked before was
// aborted; and one its host, in contact, said it cannot suspend is recorded refused and asked
// again each askAgainEvery, since a host's capability changes with a restart or an upgrade.
func (c *Controller) carrySuspensions(ctx context.Context) error {
	open, err := c.alloc.OpenScheduleSuspensions(ctx)
	if err != nil {
		return fmt.Errorf("schedulectl: read the open suspends: %w", err)
	}

	now := c.now()
	seen := make(map[string]bool, len(open))

	for i := range open {
		run := open[i]
		seen[run.ID] = true

		ws, err := c.alloc.Workspace(ctx, run.WorkspaceID)
		if err != nil && !errors.Is(err, alloc.ErrWorkspaceNotFound) {
			c.log.Warn("a scheduled run's workspace could not be read", "run", run.ID, "error", err)

			continue
		}

		var suspension schedule.Suspension

		switch {
		case errors.Is(err, alloc.ErrWorkspaceNotFound), stopped(run, ws), c.computeEnded(ctx, ws):
			suspension = schedule.SuspensionDone
		case keptForHome(run) && usedSince(ws, run.EndedAt) && ws.Request == workspace.RequestNone:
			// ITS OWNER HAS USED IT SINCE ITS REMOVAL WAS REFUSED FOR THE HOME (#1182): theirs now.
			suspension = schedule.SuspensionDone
		case ws.State != workspace.StateRunning, ws.Request != workspace.RequestNone:
			continue
		case run.Suspension == schedule.SuspensionRefused && now.Sub(c.asked[run.ID]) < askAgainEvery:
			continue
		default:
			c.asked[run.ID] = now
			err := c.removals.SuspendOn(ctx, ws.ID, run.ComputeID, "schedule:"+run.ScheduleID)

			switch {
			case err == nil:
				suspension = schedule.SuspensionRequested
			case errors.Is(err, alloc.ErrWorkspaceMoved):
				// NO LONGER ON THE RUN'S COMPUTE since it was read (#1426), suspended, recovering or
				// resumed onto another: no longer the run's agent to stop, as stopped says.
				suspension = schedule.SuspensionDone
			case errors.Is(err, alloc.ErrHostCannot), errors.Is(err, alloc.ErrNoSealingKey):
				// SAID FOR GOOD NOW, by its host or by a deployment with no key to seal a
				// suspension under: asked again each askAgainEvery, never every pass.
				c.log.Warn("an ended run's workspace cannot be suspended now; asked again later", "run", run.ID,
					"error", err)

				suspension = schedule.SuspensionRefused
			default:
				c.log.Info("an ended run's workspace's suspend was not asked now; asked again next pass", "run",
					run.ID, "error", err)

				continue
			}
		}

		if suspension == run.Suspension {
			continue
		}

		if _, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
			r.Suspension = suspension

			return nil
		}); err != nil && !errors.Is(err, alloc.ErrFenced) {
			c.log.Warn("a scheduled run's suspend was not recorded", "run", run.ID, "error", err)
		}
	}

	for id := range c.asked {
		if !seen[id] {
			delete(c.asked, id)
		}
	}

	return nil
}

// computeEnded says a workspace recovering still names a compute the ledger proves ended: the
// recovery keeps its compute's id, which no longer runs anything.
func (c *Controller) computeEnded(ctx context.Context, ws workspace.Workspace) bool {
	if ws.State != workspace.StateNeedsRecovery || ws.CurrentCompute == "" {
		return false
	}

	cmp, err := c.alloc.WorkspaceCompute(ctx, ws.CurrentCompute)

	return err == nil && (cmp.Phase == workspace.PhaseGone || cmp.Phase == workspace.PhaseRefused)
}

// stopped says ws no longer runs the run's agent on the run's compute, whoever stopped it:
// suspended, being or been removed, failed, recovering from its compute's proved end, or
// running on another compute. A suspend or a resume under way is not yet either.
func stopped(run schedule.Run, ws workspace.Workspace) bool {
	switch ws.State {
	case workspace.StateSuspended, workspace.StateDestroying, workspace.StateDestroyed, workspace.StateFailed:
		return true
	case workspace.StateNeedsRecovery:
		// ONLY ONCE ITS COMPUTE IS PROVED ENDED: one still held may run its agent yet.
		return ws.CurrentCompute == ""
	}

	return run.ComputeID != "" && ws.CurrentCompute != "" && ws.CurrentCompute != run.ComputeID
}
