package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/workspace"
)

// Computes carries a compute lease to a host and back: the one start, stop and
// presence a workspace's VMM, a golden's builder and a browser session's VMM (#1022)
// are each carried through, recording in the ledger only what a node's answer proves.
// The workspace controller holds one, and the browser session controller another, each
// for the computes it carries.
type Computes struct {
	ledger *alloc.Allocator
	wire   Wire
	log    *slog.Logger
	now    func() time.Time

	// findEvery is how often a running compute's host is asked whether its instance
	// exists, and absenceGrace how far apart two absences must be to prove it gone.
	// absentSince and lastFind are this process's observations, kept only in memory:
	// a restarted controller starts each run again, which delays a proof and never
	// makes one.
	findEvery    time.Duration
	absenceGrace time.Duration
	// mu guards the observations, which a controller carrying several hosts' computes at
	// once reads and writes from each; it is never held across a command.
	mu          sync.Mutex
	absentSince map[string]time.Time
	lastFind    map[string]time.Time
	// notAttempted is this process's run of starts a host answered not attempted, by compute
	// (#1687's follow-up), kept only in memory: a restarted controller asks at once and starts
	// the run again.
	notAttempted map[string]*startRun

	// homes names the home a workspace's destroy lets go of, nil for a deployment that
	// gives none (homes.go).
	homes Homes
}

// NewComputes carries computes over wire, recording in a, asking a running compute's
// host whether its instance exists every findEvery and taking two absences grace apart
// as proof it is gone.
func NewComputes(a *alloc.Allocator, wire Wire, log *slog.Logger, now func() time.Time, findEvery,
	grace time.Duration,
) (*Computes, error) {
	if a == nil || wire == nil {
		return nil, errors.New("workspacectl: computes are carried over the ledger and the node wire")
	}

	if log == nil {
		log = slog.Default()
	}

	if now == nil {
		now = time.Now
	}

	return &Computes{ledger: a, wire: wire, log: log, now: now, findEvery: findEvery, absenceGrace: grace,
		absentSince: map[string]time.Time{}, lastFind: map[string]time.Time{},
		notAttempted: map[string]*startRun{}}, nil
}

// startRun is a run of a compute's resumes its host answered not attempted: the node process that
// answered, when the first was seen, how many, when the resume may be asked again, and whether it
// was said past its threshold.
type startRun struct {
	incarnation string
	since, next time.Time
	asks        int
	said        bool
	// words is what was last said on its workspace, so a reason that changes is said again.
	words string
}

// A resume its host answered not attempted is asked again after startRetryFirst, the interval
// doubling with each answer to startRetryMax, so a host that cannot take it (its generation is that
// host's alone, and it has no room for its scratch) is not asked every pass for ever; once the run
// has lasted startWaitSaid, it is said once, as a warning and on its workspace, which its show reads
// (#1687's follow-up). A golden's build its host could not say of waits the same (#2402, buildUnread). A
// create, a fork and a browser session are asked again every pass as before, since each has a window of
// its own to start in or none at all.
// startWaitingWords is what a waiting resume's workspace is told: billet's words, never its host's,
// which can name the host.
const startWaitingWords = "its host has not taken it, which happens while the host has no room for its " +
	"scratch or takes no work; it is asked again, less often, and never given up"

const (
	startRetryFirst = 5 * time.Second
	startRetryMax   = 5 * time.Minute
	startWaitSaid   = 10 * time.Minute
)

// StartHeld says whether cmp's resume, answered not attempted, or its golden's build, waits before it is asked again
// (#1687's follow-up); a node process other than the one that answered starts the run again.
// Asked before anything is prepared for the resume, and again where it is sent.
func (c *Computes) StartHeld(cmp workspace.Compute) bool {
	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)

	c.mu.Lock()
	defer c.mu.Unlock()

	r := c.notAttempted[cmp.ID]

	switch {
	case r == nil:
		return false
	case ok && target.Incarnation != r.incarnation:
		delete(c.notAttempted, cmp.ID)

		return false
	}

	return c.now().Before(r.next)
}

// startAnswered ends cmp's run of starts not attempted: its host answered something else.
func (c *Computes) startAnswered(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	delete(c.notAttempted, id)
}

// storageDeniedWords is what a resume refused for a deny list covering its home's storage network
// says on its workspace (#1470), from a process at the wire that says it, empty for any other: the
// operator's own configuration, each held to a prefix's grammar before it is said.
func storageDeniedWords(res *nodeapi.WorkspaceResult, wire int) string {
	if res == nil || res.StorageDenied == nil || wire < nodeapi.VersionStorageDenied {
		return ""
	}

	deny, err := netip.ParsePrefix(res.StorageDenied.Deny)
	if err != nil {
		return ""
	}

	storage, err := netip.ParsePrefix(res.StorageDenied.Storage)
	if err != nil {
		return ""
	}

	return fmt.Sprintf("server.workspaces.network.egress.deny's %s covers %s, the storage network its owner's home "+
		"is reached on; it resumes once the deny list leaves that network, and is asked again until then",
		deny, storage)
}

// buildUnread counts one more ask of cmp's golden build its host could not answer for, last for why, holds the next
// back (startRetryFirst, doubling to startRetryMax), and says so on its golden (#2402). It never fails the golden:
// what became of the launch is could-not-tell, however long that lasts.
func (c *Computes) buildUnread(ctx context.Context, cmp workspace.Compute, incarnation, why string) error {
	now := c.now()

	c.mu.Lock()

	r := c.notAttempted[cmp.ID]
	if r == nil || r.incarnation != incarnation {
		r = &startRun{incarnation: incarnation, since: now}
		c.notAttempted[cmp.ID] = r
	}

	r.asks++
	r.next = now.Add(min(startRetryFirst<<min(r.asks-1, 10), startRetryMax))

	c.mu.Unlock()

	if why == "" {
		why = "its host said nothing of it"
	}

	return c.ledger.NoteGoldenWaiting(ctx, cmp.GoldenID, why, startRetryMax)
}

// noteBuildAnswer holds back a golden's build its host could not say of (buildUnread), and has its golden stop saying
// it waits at any other answer (#2402). One not attempted for a reason of its host's own is asked again every pass,
// as every start but a resume is, and leaves how often the build was unread as it was. A note that could not be
// written is logged and never an answer: what the answer proves is recorded whatever became of it.
func (c *Computes) noteBuildAnswer(ctx context.Context, cmp workspace.Compute, incarnation string,
	res nodeapi.CommandResult,
) {
	// THOUGH THE PASS WAS CANCELLED, as what the answer proves is.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
	defer cancel()

	var err error

	switch ws := res.Workspace; {
	case !res.OK && ws.NotAttempted && ws.RootRefused == nodeapi.RootUnmeasured,
		!res.OK && !ws.NotAttempted && !ws.NothingStarted && !ws.Stopped:
		err = c.buildUnread(ctx, cmp, incarnation, res.Error)
	case res.OK:
		// ITS NOTE GOES WITH THE WRITE THAT RECORDS IT RUNNING.
		c.startAnswered(cmp.ID)
	default:
		if !ws.NotAttempted {
			c.startAnswered(cmp.ID)
		}

		err = c.ledger.NoteGoldenWaiting(ctx, cmp.GoldenID, "", startRetryMax)
	}

	if err != nil {
		c.log.Warn("could not record on a golden whether its build waits", "golden", cmp.GoldenID,
			"compute", cmp.ID, "error", err)
	}
}

// startNotAttempted counts one more start of cmp its host answered not attempted for why, holds
// the next ask back, and once the run has lasted startWaitSaid says so, once: as a warning, and
// on cmp's workspace while it starts on it. One whose host said the operator must change something
// (said, #1470) is said at once, in those words.
func (c *Computes) startNotAttempted(ctx context.Context, cmp workspace.Compute, incarnation, why, said string) {
	now := c.now()

	c.mu.Lock()

	r := c.notAttempted[cmp.ID]
	if r == nil || r.incarnation != incarnation {
		r = &startRun{incarnation: incarnation, since: now}
		c.notAttempted[cmp.ID] = r
	}

	r.asks++
	r.next = now.Add(min(startRetryFirst<<min(r.asks-1, 10), startRetryMax))

	// SAID AGAIN WHEN WHAT IS SAID CHANGES (#1470): a deny list fixed, the resume then not attempted for
	// another reason, says that reason, never the denial that passed; and a reason without words of
	// its own is said only past the threshold, its denial forgotten until then.
	words := startWaitingWords
	if said != "" {
		words = said
	}

	due := said != "" || now.Sub(r.since) >= startWaitSaid
	say := due && (!r.said || words != r.words)
	forget := !due && r.said

	if say {
		r.said, r.words = true, words
	}

	if forget {
		r.said, r.words = false, ""
	}

	since, asks, next := r.since, r.asks, r.next

	c.mu.Unlock()

	if forget {
		if err := c.ledger.ForgetStartWaiting(ctx, cmp.WorkspaceID); err != nil {
			c.log.Warn("could not forget a waiting start's reason that passed; it is said again at the next answer",
				"workspace", cmp.WorkspaceID, "compute", cmp.ID, "error", err)

			c.mu.Lock()
			r.said, r.words = true, ""
			c.mu.Unlock()
		}

		return
	}

	if !say {
		return
	}

	if said != "" {
		c.log.Warn("a resume its host did not attempt says what the operator must change, on its workspace; it is "+
			"asked again, less often", "compute", cmp.ID, "node", cmp.Node, "since", since, "asks", asks, "next", next,
			"reason", why)
	} else {
		c.log.Warn("a resume its host keeps not attempting has waited past its threshold; it is asked again, less "+
			"often", "compute", cmp.ID, "node", cmp.Node, "since", since, "asks", asks, "next", next, "reason", why)
	}

	// THE OWNER IS TOLD WHY, NEVER WHICH HOST: the host's words are the log's, above, and what the
	// operator must change is said in the operator's own configuration's words.
	if err := c.ledger.NoteStartWaiting(ctx, cmp.WorkspaceID, cmp.ID, words, since); err != nil {
		c.log.Warn("could not record a waiting start on its workspace; it is said again at the next answer",
			"workspace", cmp.WorkspaceID, "compute", cmp.ID, "error", err)

		c.mu.Lock()
		r.said = false
		c.mu.Unlock()
	}
}

// forgetSaid has a start's run of not-attempted answers say its reason again, its note forgotten for
// another's (#1447).
func (c *Computes) forgetSaid(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if r := c.notAttempted[id]; r != nil {
		r.said, r.words = false, ""
	}
}

// GoldenEvidence is a golden's ledger record as a restore carries it back to its node.
func GoldenEvidence(g workspace.Golden) *nodeapi.SnapshotEvidence { return goldenEvidence(g) }

// ResultErr is a command's failure as an error, nil for one that succeeded.
func ResultErr(res nodeapi.CommandResult, err error) error { return resultErr(res, err) }

// ForgetAbsence drops this process's observations of one compute, so a run of absences
// starts again.
func (c *Computes) ForgetAbsence(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	delete(c.absentSince, id)
}

// Ask sends one command to a compute's host, fenced to the backend placement chose
// and, when given, to one node process.
func (c *Computes) Ask(ctx context.Context, node string, kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand,
	fence nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	res, incarnation, err := c.wire.WorkspaceCommand(ctx, node, kind, body, fence)
	if err != nil {
		return res, incarnation, fmt.Errorf("%s on %s: %w", kind, node, err)
	}

	if res.Workspace == nil {
		res.Workspace = &nodeapi.WorkspaceResult{}
	}

	return res, incarnation, nil
}

// Launch asks a compute's host to start it, recording the process that takes the
// command before it is sent, and records what the answer proves: running, refused
// only when it proved nothing started, and otherwise nothing, so the next pass asks
// again and an ambiguous start stays charged.
func (c *Computes) Launch(ctx context.Context, cmp workspace.Compute, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand,
) (bool, error) {
	_, started, err := c.Start(ctx, cmp, kind, body)

	return started, err
}

// Start is Launch, answering also what the node said of a start it proved (a browser
// session's start carries what its engine verified), and of one it answered and did not take,
// as StartAt does.
func (c *Computes) Start(ctx context.Context, cmp workspace.Compute, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand,
) (*nodeapi.WorkspaceResult, bool, error) {
	return c.StartAt(ctx, cmp, kind, body, 0)
}

// StartAt is Start held to a process at minWire at least, whatever the body says: a start
// whose later commands only that wire carries (a browser context's save) never runs on a
// process that could not take them. A start its node answered not attempted, or without
// saying whether anything started, answers what the node said beside it, for a caller that
// reads it (a browser start's ProfileAbsent, #1187); only a start it took answers started.
func (c *Computes) StartAt(ctx context.Context, cmp workspace.Compute, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand, minWire int,
) (*nodeapi.WorkspaceResult, bool, error) {
	// A RESUME ITS HOST ANSWERED NOT ATTEMPTED WAITS ITS TURN (#1687's follow-up), before anything is
	// recorded of this attempt.
	// AND A GOLDEN'S BUILD ITS HOST COULD NOT SAY OF (#2402), whose every ask may cost its store a clone.
	if (kind == nodeapi.CommandWorkspaceResume || kind == nodeapi.CommandGoldenBuild) && c.StartHeld(cmp) {
		return nil, false, nil
	}

	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok {
		return nil, false, nil
	}

	epoch, err := c.ledger.MarkComputeLaunching(ctx, cmp.ID, cmp.Epoch, target.Incarnation)
	if err != nil {
		return nil, false, err
	}

	body.Compute, body.Provider = cmp.ID, cmp.Provider

	res, _, err := c.Ask(ctx, cmp.Node, kind, body, nodeplane.WorkspaceDispatch{
		Incarnation: target.Incarnation, Provider: cmp.Provider, MinWire: minWire,
	})
	if err != nil {
		// NO ANSWER AT ALL IS COULD-NOT-TELL TOO, but a pass that ended asked nothing of its host.
		if kind == nodeapi.CommandGoldenBuild && ctx.Err() == nil {
			err = errors.Join(err, c.buildUnread(ctx, cmp, target.Incarnation, scrubbedCommand(err.Error(), body)))
		}

		return nil, false, err
	}

	// WHAT THE NODE SAID IS LOGGED AND RECORDED BELOW, and never with a token or a key the
	// start carried in it.
	res.Error = scrubbedCommand(res.Error, body)

	// A RUN OF RESUMES NOT ATTEMPTED ENDS WITH ANY OTHER ANSWER.
	switch {
	case kind != nodeapi.CommandWorkspaceResume:
	case !res.OK && res.Workspace.NotAttempted:
		c.startNotAttempted(ctx, cmp, target.Incarnation, res.Error, storageDeniedWords(res.Workspace, target.Wire))
	default:
		c.startAnswered(cmp.ID)
	}

	// THE REVISION ITS GOLDEN'S FORKS PROVE, as this fork proved it (#1321), from a process at
	// the wire that says it, and only beside its own word that the golden is too old for the start,
	// which no revision a scheduled run takes can be: a revision the answer does not stand behind
	// pins nothing on a golden every node restores.
	if res.Workspace != nil && res.Workspace.GoldenTooOld && target.Wire >= nodeapi.VersionGoldenRevision &&
		!guesthold.RunsScheduled(res.Workspace.GoldenRevision) {
		recordRevision(ctx, c.ledger, c.log, cmp.GoldenID, res.Workspace.GoldenRevision)
	}

	if kind == nodeapi.CommandGoldenBuild {
		c.noteBuildAnswer(ctx, cmp, target.Incarnation, res)
	}

	switch {
	case res.OK:
		// RECORDED THOUGH THE PASS WAS CANCELLED: the node took the start, and whatever it
		// carried is in its guest; only the claim and the compute's epoch fence the write.
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
		defer cancel()

		// THE SIZE ITS CHECKOUT WAS READ AT, in the same transaction (#516), so a crash between
		// them never leaves it running on what was not recorded.
		if _, err := c.ledger.MarkComputeRunningWithCheckout(recordCtx, cmp.ID, epoch,
			provedCheckoutBytes(kind, target.Wire, res.Workspace)); err != nil {
			return nil, false, err
		}

		return res.Workspace, true, nil
	case res.Workspace.NotAttempted:
		// NOTHING ACTED ON THIS ATTEMPT, so the start is asked again on a later pass,
		// the compute charged throughout. It goes back to placed only when this was its
		// first attempt: a compute already launching may have been started by an
		// earlier attempt whose answer was lost, and placed would let a destroy release
		// it unasked and a golden build lose the process its evidence must come from.
		c.log.Info("a start was not attempted; it is asked again", "compute", cmp.ID, "node", cmp.Node,
			"reason", res.Error)

		if cmp.Phase != workspace.PhasePlaced {
			return res.Workspace, false, nil
		}

		// RECORDED THOUGH THE PASS WAS CANCELLED: a stop that cancels a queued start is
		// when the plane proves it undelivered, and a placed compute left launching
		// would read after a restart as one that may have begun. The compute's epoch
		// and the controller's claim still fence the write.
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
		defer cancel()

		return res.Workspace, false, c.ledger.MarkComputeUnattempted(recordCtx, cmp.ID, epoch)
	case res.Workspace.Stopped:
		// NO VMM, AND A CHECKOUT THAT MAY HOLD A GUEST'S WRITES (#976): a start whose
		// answer was lost after its guest ran, and whose VMM then ended. The compute is
		// gone on the node's proof, and the workspace goes to recovery, its checkout
		// kept, rather than destroyed as one that never ran.
		c.log.Warn("a start left no VMM and a checkout that may hold a guest's writes; the workspace needs "+
			"recovery", "compute", cmp.ID, "node", cmp.Node, "reason", res.Error)

		// AND WHAT ITS GUEST WROTE TO ITS HOME IS COULD-NOT-TELL (#1316): nothing settled it.
		if err := c.endedUnsettled(ctx, cmp); err != nil {
			return nil, false, err
		}

		return nil, false, c.ledger.MarkComputeGone(ctx, cmp.ID, epoch, workspace.ProofTeardownStopped, "")
	case target.Wire >= nodeapi.VersionGoldenRootHold && kind == nodeapi.CommandGoldenBuild &&
		res.Workspace.NothingStarted && heldRootRefused(res.Workspace):
		// ITS ROOT REFUSED BEFORE ANYTHING WAS CLONED (#516 stage 4c): the builder refused, its golden failed
		// saying what it needs and the command that asks for it again, and a size it said recorded from this
		// process alone, all in one transaction.
		return nil, false, c.refuseHeldRoot(ctx, cmp, epoch, res.Workspace)
	case res.Workspace.NothingStarted:
		// A HOST THAT NO LONGER HOLDS THE GOLDEN is recorded so, in the transaction that
		// refuses the start, so that no later create of an unshared golden is placed
		// where its restore cannot start and no refusal waits on a fetch that cannot be.
		goldenAbsent := res.Workspace.Absent && kind != nodeapi.CommandGoldenBuild

		detail := "the node proved nothing started: " + res.Error
		if tooOld := goldenTooOld(res.Workspace); tooOld != "" {
			detail = tooOld
		}

		// A STRICT SESSION REFUSED FOR ITS EGRESS (#1565) is said in billet's closed words alone.
		switch res.Workspace.EgressRefused {
		case "egress_mismatch":
			detail = workspace.EgressMismatchDetail
		case "egress_unmeasured":
			detail = workspace.EgressUnmeasuredDetail
		}

		return nil, false, errors.Join(c.ledger.MarkComputeRefused(ctx, cmp.ID, epoch, detail, goldenAbsent),
			forkRefusal(kind, res.Workspace))
	default:
		return res.Workspace, false, errors.Join(fmt.Errorf("%s of %s on %s did not answer whether anything "+
			"started: %s", kind, cmp.ID, cmp.Node, res.Error), forkRefusal(kind, res.Workspace))
	}
}

// recordRevision records the barrier revision a node said golden's forks prove (#1321), on a
// context of its own so a cancelled pass still records what the node said. A failure is logged
// and fails nothing: the revision stays could-not-tell, which a later launch refused for the
// golden may still record, and which decides nothing meanwhile.
func recordRevision(ctx context.Context, ledger *alloc.Allocator, log *slog.Logger, golden string, revision int) {
	if golden == "" || revision <= 0 {
		return
	}

	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
	defer cancel()

	if recorded, err := ledger.RecordGoldenRevision(recordCtx, golden, revision); err != nil {
		log.Warn("could not record a golden's barrier revision; it stays could-not-tell", "golden", golden,
			"revision", revision, "error", err)
	} else if recorded {
		log.Info("recorded the barrier revision a golden's forks prove", "golden", golden, "revision", revision)
	}
}

// goldenTooOld is the closed detail a failed start's compute records where its node said its
// golden is too old for the scheduled task it was asked (#1321), and nothing otherwise.
func goldenTooOld(res *nodeapi.WorkspaceResult) string {
	if res != nil && res.GoldenTooOld {
		return workspace.GoldenTooOldDetail
	}

	return ""
}

// ForkRefused is a fork's start, or its view, its host refused for good (#1150), for
// Reason, one of the wire's closed set: the fork is ended, never asked again.
type ForkRefused struct {
	Reason nodeapi.ForkRefusal
}

func (e *ForkRefused) Error() string { return "the fork cannot be made: " + string(e.Reason) }

// forkRefusal is a fork's start answered refused for good, nil for anything else: only a
// fork's start or a view is ended by one, and only for a reason of the closed set.
func forkRefusal(kind nodeapi.CommandKind, res *nodeapi.WorkspaceResult) error {
	if (kind != nodeapi.CommandWorkspaceFork && kind != nodeapi.CommandWorkspaceView) || res == nil ||
		!res.ForkRefused.Valid() {
		return nil
	}

	return &ForkRefused{Reason: res.ForkRefused}
}

// Stop asks a compute's host to stop it, and releases its charge only on the host's
// proof it is gone.
func (c *Computes) Stop(ctx context.Context, cmp workspace.Compute) error {
	return c.stop(ctx, cmp, "")
}

// StopBrowserSession is Stop of a browser session's compute, naming its session to a node that
// holds the teardown to it (#1138), so an instance under the compute's name recorded as another
// session's is never stopped.
func (c *Computes) StopBrowserSession(ctx context.Context, cmp workspace.Compute, session string) error {
	return c.stop(ctx, cmp, session)
}

func (c *Computes) stop(ctx context.Context, cmp workspace.Compute, session string) error {
	if cmp.Phase == workspace.PhasePlaced {
		// NEVER ASKED OF ANY HOST, so nothing can have started for it.
		return c.ledger.MarkComputeRefused(ctx, cmp.ID, cmp.Epoch, "stopped before any host was asked to start it", false)
	}

	epoch, err := c.ledger.MarkComputeStopping(ctx, cmp.ID, cmp.Epoch)
	if err != nil {
		return err
	}

	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok {
		return nil
	}

	// THE HOME ITS NODE LETS GO OF once the VMM is proved gone (#513): read before the
	// destroy is asked, which waits when it cannot be told.
	// A HINT, SO A DESTROY IS NEVER HELD FOR IT: one that cannot be named now goes without.
	home, err := c.namedHome(ctx, cmp, target.Wire)
	if err != nil {
		c.log.Warn("a destroy goes without naming its home, which could not be read", "compute", cmp.ID,
			"error", err)

		home = nil

		// AND WHAT BECOMES OF IT IS COULD-NOT-TELL (#1316): nothing recorded answers for it.
		if cmp.Kind == workspace.KindWorkspace {
			c.setHome(ctx, cmp.WorkspaceID, cmp, nodeapi.HomeUnanswered)
		}
	}

	// A WORKSPACE'S VMM IS TORN DOWN ONLY BY A PROCESS THAT LETS GO OF ITS CHECKOUT, AND
	// WHOSE "GONE" IS A PROOF: an older one, a host downgraded under it, would stop the
	// VMM, answer stopped and leave the checkout mapped, or answer absent a VMM under a
	// chroot base it no longer searches (#1085), so the stop waits, charged, until the
	// host speaks the store's wire.
	dispatch := nodeplane.WorkspaceDispatch{}

	switch cmp.Kind {
	case workspace.KindWorkspace:
		dispatch.MinWire = nodeapi.VersionWorkspaceStore
	case workspace.KindBrowserSession:
		// A BROWSER SESSION'S VMM BY A PROCESS THAT KNOWS ONE (#1022); from
		// VersionBrowserTeardown its destroy holds the instance to the session its restore
		// recorded (#1138).
		dispatch.MinWire = nodeapi.VersionBrowserSessions
	}

	// COULD-NOT-TELL UNTIL ITS NODE SAYS (#1316), as a removal's is.
	c.homeUnanswered(ctx, cmp.WorkspaceID, cmp, home)

	cmd := nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider, Home: home}

	// ITS SESSION, TO A NODE THAT HOLDS THE TEARDOWN TO IT (#1138); an older one destroys by the
	// compute's name, as it always did.
	if cmp.Kind == workspace.KindBrowserSession && target.Wire >= nodeapi.VersionBrowserTeardown {
		cmd.BrowserSession = session
	}

	res, _, err := c.Ask(ctx, cmp.Node, nodeapi.CommandWorkspaceDestroy, cmd, dispatch)
	if err != nil {
		return err
	}

	if !res.OK {
		return fmt.Errorf("stop %s on %s: %s", cmp.ID, cmp.Node, res.Error)
	}

	if !res.Workspace.Stopped {
		// REQUESTED IS NOT STOPPED: the charge stays until a later answer proves it.
		return nil
	}

	// WHAT BECAME OF ITS OWNER'S HOME, before the proof (#1316): a write that fails holds the
	// proof for a later pass, whose stop finds no VMM and records the home unanswered.
	if err := c.recordHome(ctx, cmp.WorkspaceID, cmp, home, target.Wire, res.Workspace); err != nil {
		return err
	}

	return c.ledger.MarkComputeGone(ctx, cmp.ID, epoch, workspace.ProofTeardownStopped, "")
}

// Presence asks a running compute's host whether its instance still exists, and
// records the compute gone when the host has positively found none twice, the two
// answers at least the absence grace apart: a host that rebooted under a workspace.
// It touches nothing on the host. An answer that is not a positive finding (an
// error, a host not registered) starts the run again, because "could not tell" is
// not "absent".
func (c *Computes) Presence(ctx context.Context, cmp workspace.Compute) (bool, error) {
	gone, _, err := c.Observe(ctx, cmp)

	return gone, err
}

// Observe is Presence, and also whether the instance its host found is proved ended by that host
// (#1798): its process exited, as its backend proves it, which only a process at
// VersionVMMEnded says. A VMM whose jail outlived it is found, and only this says it is no more.
func (c *Computes) Observe(ctx context.Context, cmp workspace.Compute) (bool, bool, error) {
	now := c.now()

	c.mu.Lock()
	last, asked := c.lastFind[cmp.ID]
	c.mu.Unlock()

	if asked && now.Sub(last) < c.findEvery {
		return false, false, nil
	}

	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok {
		c.ForgetAbsence(cmp.ID)

		return false, false, nil
	}

	c.mu.Lock()
	c.lastFind[cmp.ID] = now
	c.mu.Unlock()

	// THE GRACE RUNS FROM THE FIRST ABSENCE'S RECEIPT TO THE CONFIRMING ASK'S
	// DISPATCH (now), so a slow first answer cannot fill it: the two observations are
	// at least the grace apart in what the host saw.
	res, _, err := c.wire.WorkspaceCommand(ctx, cmp.Node, nodeapi.CommandWorkspaceFind,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider}, nodeplane.WorkspaceDispatch{})
	received := c.now()

	switch {
	case err != nil || !res.OK:
		c.ForgetAbsence(cmp.ID)

		return false, false, resultErr(res, err)
	case res.Workspace == nil:
		// AN ANSWER THAT CARRIES NO OBSERVATION IS NO ABSENCE: only the node's own finding
		// of nothing is one, and a run of absences starts again.
		c.ForgetAbsence(cmp.ID)

		return false, false, fmt.Errorf("%s answered a find of %s with no observation", cmp.Node, cmp.ID)
	}

	if res.Workspace.Found {
		c.ForgetAbsence(cmp.ID)

		// THE SIZE OF THE CHECKOUT IT HOLDS, which measures a workspace that launched before its
		// size was read (#516): an observation, recorded beside the finding and deciding nothing of it.
		c.recordFound(ctx, cmp, target.Wire, res.Workspace)

		// ENDED ONLY ON THE NODE'S PROOF, AND ONLY FROM A PROCESS THAT SAYS IT (#1798).
		return false, res.Workspace.Ended && !res.Workspace.Running && target.Wire >= nodeapi.VersionVMMEnded, nil
	}

	c.mu.Lock()
	first, seen := c.absentSince[cmp.ID]
	if !seen {
		c.absentSince[cmp.ID] = received
	}
	c.mu.Unlock()

	if !seen || now.Sub(first) < c.absenceGrace {
		return false, false, nil
	}

	c.log.Warn("a running compute's host has found no instance for it twice, across the grace; it is "+
		"recorded gone", "compute", cmp.ID, "node", cmp.Node, "kind", cmp.Kind, "absent_since", first)

	c.mu.Lock()
	delete(c.absentSince, cmp.ID)
	delete(c.lastFind, cmp.ID)
	c.mu.Unlock()

	// A VMM THAT ENDED BY ITSELF settled nothing (#1316): what its home holds of its guest's
	// last writes is could-not-tell, recorded before the proof, which waits for a later pass
	// when the write fails.
	if err := c.endedUnsettled(ctx, cmp); err != nil {
		return false, false, err
	}

	return true, false, c.ledger.MarkComputeGone(ctx, cmp.ID, cmp.Epoch, workspace.ProofInventoryAbsent, "")
}

// Forget drops what this process observed of computes that are no
// longer open, so a later run of absences never pairs with an earlier one.
func (c *Computes) Forget(open map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, m := range []map[string]time.Time{c.absentSince, c.lastFind} {
		for id := range m {
			if !open[id] {
				delete(m, id)
			}
		}
	}

	for id := range c.notAttempted {
		if !open[id] {
			delete(c.notAttempted, id)
		}
	}
}

// EnsureGolden makes sure a host holds a golden before a restore of it is asked
// there: published where it was captured, fetched elsewhere on the same store.
func (c *Computes) EnsureGolden(ctx context.Context, node string, g workspace.Golden) (bool, error) {
	copies, err := c.ledger.GoldenCopies(ctx, g.ID)
	if err != nil {
		return false, err
	}

	if copies[node] == workspace.CopyPresent {
		return true, nil
	}

	if _, ok := c.wire.WorkspaceTargetOf(node); !ok {
		return false, nil
	}

	res, _, err := c.Ask(ctx, node, nodeapi.CommandGoldenFetch, nodeapi.WorkspaceCommand{
		Snapshot: g.Snapshot, Golden: goldenEvidence(g), Store: g.StoreID,
	}, nodeplane.WorkspaceDispatch{})
	if err != nil {
		return false, err
	}

	if !res.OK {
		return false, fmt.Errorf("fetch golden %s to %s: %s", g.ID, node, res.Error)
	}

	return true, c.ledger.MarkGoldenCopy(ctx, g.ID, node, workspace.CopyPresent)
}

// heldRootRefused says res is a golden build's root refused for good (#516 stage 4c): past its reservation, on
// another store, or on a provider that holds none. A root its node could not measure is not attempted instead.
func heldRootRefused(res *nodeapi.WorkspaceResult) bool {
	switch res.RootRefused {
	case nodeapi.RootOverReservation, nodeapi.RootStoreMismatch, nodeapi.RootUnheld:
		return true
	default:
		return false
	}
}

// refuseHeldRoot records cmp's golden build refused for its root as res says (#516 stage 4c).
func (c *Computes) refuseHeldRoot(ctx context.Context, cmp workspace.Compute, epoch int64,
	res *nodeapi.WorkspaceResult,
) error {
	g, err := c.ledger.Golden(ctx, cmp.GoldenID)
	if err != nil {
		return err
	}

	var (
		refusal alloc.RootRefusal
		detail  string
	)

	switch res.RootRefused {
	case nodeapi.RootOverReservation:
		refusal = alloc.RootRefusal{Generation: res.RootGeneration, Bytes: res.RootNeeded}
		detail = fmt.Sprintf("its node refused its root before cloning it: %s needs %s, and its build reserved %s",
			res.RootGeneration, config.ByteSize(res.RootNeeded).Approx(), config.ByteSize(g.ReservedBytes).Approx())
	case nodeapi.RootStoreMismatch:
		detail = "its node refused its root before cloning it: the node is not on the store it was placed in, " +
			g.StoreID
	default:
		detail = "its node refused its root before cloning it: its provider holds no build's root to what it reserved"
	}

	// A SIZE THE NODE SAID THAT IS NO SIZE fails the golden all the same, and records nothing.
	if refusal.Bytes != 0 && (refusal.Generation == "" || !alloc.BelievableRootBytes(refusal.Bytes)) {
		refusal = alloc.RootRefusal{}
	}

	recorded, err := c.ledger.RefuseGoldenBuildForRoot(ctx, cmp.ID, epoch, string(res.RootRefused), refusal, detail)
	if err != nil {
		return err
	}

	c.log.Warn("a golden's build was refused for its root; the golden failed", "golden", g.ID, "compute", cmp.ID,
		"node", cmp.Node, "reason", res.RootRefused, "needed", res.RootNeeded, "reserved", g.ReservedBytes,
		"size_recorded", recorded)

	return nil
}
