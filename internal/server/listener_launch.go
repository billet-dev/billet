package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
)

// assign moves one escrowed lease to the job GitHub gave it, and reports which
// lease that was.
//
// Returning the lease is what lets the caller launch OUTSIDE this function's
// mutex. The bool says whether there is anything to launch at all — a request
// already running, or one declined for want of escrow, needs nothing started.
// Explicit rather than a nil lease, because "no value and no error" is exactly
// the shape a caller mishandles without noticing.
func (l *Listener) assign(ctx context.Context, job dispatch.Job) (*alloc.Lease, bool, error) {
	entry, err := l.resolveActualJob(ctx, job, resolveAcquisition, nil)
	if err != nil {
		return nil, false, err
	}
	return l.assignResolved(ctx, entry, true)
}

// assignResolved consumes the resolved assignment without losing its aliases. counted is
// whether its message said how many jobs GitHub has assigned.
func (l *Listener) assignResolved(ctx context.Context, entry resolvedJob, counted bool,
) (*alloc.Lease, bool, error) {
	commitments, err := l.resolveCommitments(ctx)
	if err != nil {
		return nil, false, err
	}
	job := entry.job

	// Held for the whole function, INCLUDING the allocator write.
	//
	// Releasing it around the write to keep heartbeats snappy looks obviously
	// right and is not: it opens a window where the write succeeds but a
	// concurrent heartbeat has already dropped the lease, so the assignment is
	// durable in the ledger and tracked nowhere in memory — capacity leaked until
	// the reaper expires it. The window is worth nothing anyway. handle() runs
	// only on the poll goroutine, so heartbeat is the sole concurrent writer, and
	// what it waits for is one local SQLite transaction against a 30-second beat.
	l.mu.Lock()
	defer l.mu.Unlock()

	var known []actualJobIdentity
	for _, c := range commitments {
		if c.heldBy(l) {
			known = append(known, c.actual)
		}
	}
	candidates := actualJobCandidates(entry.actual, entry.protocolID, known)
	if len(candidates) > 1 {
		return nil, false, fmt.Errorf("%w: assignment %d matches several commitments",
			ErrUntrustworthySession, job.RequestID)
	}
	actual := entry.actual
	if len(candidates) == 1 {
		actual = mergeActual(actual, candidates[0])
	}
	// Already ours. Retain any newly resolved aliases on redelivery as well.
	for _, c := range commitments {
		if c.promise == nil && c.heldBy(l) && sameActualJob(actual, c.actual) {
			l.runningJobs[c.key] = mergeActual(c.actual, actual)
			return nil, false, nil
		}
	}
	// The ownership key remains reserved even if its runner consumed another
	// actual job. Never overwrite the lease that must still be renewed.
	if _, ok := l.running[job.RequestID]; ok {
		return nil, false, nil
	}

	// NOR WHILE THE PREVIOUS RUN'S COMPUTE IS STILL OWED. Same reasoning as reserve: a
	// pending cleanup is addressed by request id, so accepting an assignment for that
	// id hands the old retry a container and a lease that belong to the new job.
	//
	// AND THIS IS NOT A DECLINE. Leaving a request out of AcquireJobs is a real
	// non-acquisition — GitHub can offer it to another scale set or offer it again.
	// There is no equivalent call for a job already ASSIGNED to this scale set: billet
	// does not launch it, acknowledges the message, and the job waits for GitHub's
	// pickup deadline to reassign it. A delay, not a loss, and the least bad option
	// here — holding the message unacknowledged would re-deliver it every poll and
	// block every message behind it. Doing better needs the assignment held locally
	// until the obligation clears, which needs a launch identity rather than a request
	// id. Tracked separately.
	if _, ok := l.cleanup[job.RequestID]; ok {
		l.log.Error("cannot start an assigned job while its previous run's compute is still "+
			"waiting to be destroyed; billet is not launching it and GitHub will reassign it "+
			"after its pickup deadline",
			"tier", l.tier, "request", job.RequestID)

		return nil, false, nil
	}

	// The offer may have used a different request alias. Its ownership key
	// names the promise to consume, not the request to bind on the lease.
	var lease *alloc.Lease
	var promiseKey int64
	var promiseKeys []int64
	promised := false
	for _, c := range commitments {
		if c.promise != nil && c.heldBy(l) && sameActualJob(actual, c.actual) {
			promiseKeys = append(promiseKeys, c.key)
			if !promised || c.key < promiseKey {
				lease, promiseKey, promised = c.lease, c.key, true
			}
			actual = mergeActual(actual, c.actual)
		}
	}

	if !promised {
		// No promise on file. GitHub can legitimately assign work this listener
		// never saw an offer for — after a restart, or when the offer was handled
		// by a process that is gone — so a free lease is used if there is one.
		if len(l.held) == 0 {
			// DECLINED, not fatal. Being assigned more than was advertised looks
			// like a protocol violation, but GitHub over-assigning is not the only
			// way to get here: billet's own escrow can vanish underneath an
			// acquisition — the heartbeat drops a fenced lease, a restart loses the
			// promise. Returning an error would kill the listener and take the
			// whole control plane down with it, stranding every tier's capacity
			// over one job.
			//
			// Declining keeps the invariant that matters: nothing runs without
			// escrow. The job is not acquired, GitHub reassigns it, and the
			// operator gets a loud line rather than an outage.
			l.logDecline(job)

			return nil, false, nil
		}

		lease = l.held[0]
	}

	err = l.alloc.Assign(ctx, lease.ID, lease.Epoch, job.RunID, job.RequestID)
	if held, ok := errors.AsType[*alloc.RequestHeldError](err); ok {
		// THE JOB'S FIRST MACHINE MAY STILL RUN IT, and a second one could be ended in its
		// place (#2717). NOT LOST: a direct assignment is kept until GitHub says it began or
		// ended, and once the first lease is over GitHub's count is above this tier's
		// runners, so a reconciliation buys the job one, in this process or the next. If
		// the first machine takes the job after all, nothing further is bought for it. The
		// lease bought here goes back to the escrow, for another job or to be let go.
		for _, key := range promiseKeys {
			l.held = append(l.held, l.acquiring[key].lease)
			delete(l.acquiring, key)
		}
		l.sortHeld()

		msg := "not starting a machine for an assigned job: an open lease already has its request number, " +
			"and that lease's machine may be running the job; it waits for that lease to be over, or for " +
			"another runner of its tier (billet leases held shows what holds a lease)"
		if !counted {
			// ONLY A COUNT STARTS IT LATER, and no message like this has been seen: said apart,
			// so that one is noticed.
			msg = "not starting a machine for an assigned job whose message carried no count of assigned " +
				"jobs: an open lease already has its request number; once that lease is over, the job starts " +
				"only when GitHub's count asks for a runner"
		}

		l.log.Warn(msg,
			"tier", l.tier, "request", job.RequestID, "job", job.JobID, "lease", lease.ID,
			"open_lease", held.LeaseID, "open_lease_state", held.Phase, "node", held.Node)

		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("server: assign lease %s: %w", lease.ID, err)
	}

	// Moved into running only AFTER the assignment is durable. Consuming it first
	// meant a failed Assign left the lease open in the database and absent from
	// the release path — capacity that nothing hands back and nothing reports,
	// until the reaper's TTL expires it.
	if promised {
		// One resolver-coalesced job owns these promises; only one needs a runner.
		for _, key := range promiseKeys {
			if key != promiseKey {
				l.held = append(l.held, l.acquiring[key].lease)
			}
			delete(l.acquiring, key)
		}
		l.sortHeld()
	} else {
		l.held = l.held[1:]
	}
	delete(l.heldOrder, lease.ID)

	l.running[job.RequestID] = lease
	l.runningJobs[job.RequestID] = actual

	return lease, true, nil
}

// launch starts the compute for a lease, and hands the capacity back if it will
// not start.
//
// Called with the mutex NOT held. A launch pulls images and talks to a
// hypervisor, and holding the escrow mutex across that stalls every heartbeat.
//
// A failed launch RELEASES the lease rather than keeping it. That is the
// opposite of the rule for a failed session close, and the difference is whether
// anything is running: a lease whose compute never started is backing nothing, so
// holding it withholds capacity from every other tier for no reason. GitHub
// reassigns the job when its pickup deadline passes.
func (l *Listener) launch(ctx context.Context, lease *alloc.Lease, job dispatch.Job) error {
	_, err := l.launchReporting(ctx, lease, job)

	return err
}

// launchReporting is launch, also saying whether it left compute running for the
// lease. A launch that failed can still be in l.running, when its retirement could
// not finish, so that is no answer to the question.
func (l *Listener) launchReporting(ctx context.Context, lease *alloc.Lease, job dispatch.Job) (bool, error) {
	// EVERY LAUNCH, on the pool path and the direct-assignment path alike: each
	// end of a launch dates a waiter's progress, so a waiter launching slot after
	// slot keeps its line, and one launch longer than WaiterAllowance does not.
	l.order.launchBegins(l.tier)
	l.gap.launchBegan(lease.ID)
	err := l.runner.Launch(ctx, lease, job)
	l.order.launchEnds(l.tier)

	started, err := l.launchSettled(ctx, lease, job, err)
	l.gap.launchOver(l.tier, lease.ID, started)

	return started, err
}

// launchSettled is what follows a launch's call: err is what it returned, or
// dispatch.ErrWithdrawn for a launch withdrawn before it was ever called.
func (l *Listener) launchSettled(ctx context.Context, lease *alloc.Lease, job dispatch.Job, err error) (bool, error) {
	// A WITHDRAWAL SAYS NOTHING OF THE HOST, failed or well: GitHub cancelled the job
	// before any node took its launch.
	if !errors.Is(err, dispatch.ErrWithdrawn) {
		l.order.launchResult(l.tier, err != nil)
	}

	if err == nil {
		// STILL OURS? The mutex was released for the duration of the launch, and the
		// heartbeat runs in that window: a lease the ledger said was lost has left
		// `running`, and its request may have a newer one by now.
		l.mu.Lock()
		stillOurs := l.runsLocked(job.RequestID, lease)
		l.mu.Unlock()

		if stillOurs {
			binding, regErr := l.alloc.PoolRunnerByLease(ctx, lease.ID)
			if errors.Is(regErr, alloc.ErrLeaseNotFound) {
				regErr = l.alloc.RegisterPoolRunner(ctx, alloc.PoolRunner{LeaseID: lease.ID,
					Tier: l.tier, LaunchRequestID: job.RequestID,
					RunnerName: provider.InstanceName(lease.ID), GitHubTarget: l.githubTarget})
			} else if regErr == nil && (binding.Tier != l.tier ||
				binding.LaunchRequestID != job.RequestID) {
				regErr = fmt.Errorf("%w: lease is registered for tier %q request %d",
					alloc.ErrConflict, binding.Tier, binding.LaunchRequestID)
			}
			if regErr != nil {
				return false, fmt.Errorf("server: verify pool runner for lease %s: %w", lease.ID, regErr)
			}
			return true, nil
		}

		// ITS MACHINE IS LEFT TO ITS NODE, as any lost lease's is: quarantined, the node
		// takes it over and ends it once it runs nothing; over altogether, it is the
		// node's orphan. A destroy from here would name the request, which may be
		// another machine's, and a job may have started on this one.
		l.log.Warn("the lease was lost while its machine was starting; the machine is left to its node",
			"tier", l.tier, "request", job.RequestID, "lease", lease.ID)

		return false, nil
	}

	// THE CAPACITY IS NOT HANDED BACK IF THE RUNNER IS STILL HOLDING IT.
	//
	// A launch that failed ambiguously may have started something, and the runner
	// says so by returning ErrCustody: it has taken the lease into its own
	// janitor, will keep heartbeating it, and will release it once the compute is
	// confirmed gone. Releasing here as well would double-count the capacity —
	// the listener would re-advertise it while a container is possibly running.
	if errors.Is(err, dispatch.ErrCustody) {
		l.log.Warn("a job failed to start and its compute could not be confirmed gone; "+
			"the runner is holding the capacity until it is",
			"tier", l.tier, "request", job.RequestID, "lease", lease.ID, "error", err)

		l.mu.Lock()
		if l.runsLocked(job.RequestID, lease) {
			delete(l.running, job.RequestID)
			delete(l.runningJobs, job.RequestID)
		}
		l.mu.Unlock()

		return false, nil
	}
	// THE NODE SAID NOTHING RUNS, or none was given the launch. Kept before anything here can fail, or
	// the pool pass that retries would wait for a holder the plane has forgotten.
	l.provedGone(lease.ID)

	registrationCtx, registrationCancel := withoutCancelWithin(ctx, l.releaseGrace)
	defer registrationCancel()
	registered, askErr := l.settleFailedLaunch(registrationCtx, lease)
	if askErr != nil {
		l.log.Error("the ledger could not say what a failed launch registered; its capacity stays held until "+
			"this is retried",
			"tier", l.tier, "request", job.RequestID, "lease", lease.ID, "launch_error", err, "error", askErr)
		l.parkFailedLaunch(job, lease, errors.Is(err, dispatch.ErrWithdrawn))

		return false, nil
	}
	if registered {
		return false, nil
	}
	// LAST: until it has left `running`, a heartbeat that finds its lease lost would count it
	// as a running job's.
	defer l.forgetRetired(lease.ID)

	withdrawn := errors.Is(err, dispatch.ErrWithdrawn)
	if withdrawn {
		l.log.Info("handing back the capacity of a launch withdrawn before any node took it",
			"tier", l.tier, "request", job.RequestID, "run", job.RunID, "lease", lease.ID)
	} else {
		l.log.Error("could not start the compute for an assigned job; handing the capacity back",
			"tier", l.tier, "request", job.RequestID, "run", job.RunID,
			"lease", lease.ID, "error", err)
	}

	// Not fatal. The launch already failed; failing the listener as well would
	// take every tier down over one job that GitHub will simply reassign.
	//
	// WITH ITS REASON, IN THE SAME TRANSACTION. Nothing outlives a process here
	// — the lease never held compute and archives at once — so the reason is
	// for the report: `billet leases failures` shows a failure nothing explains
	// as a row an operator cannot act on, and the node writes the same reason
	// for a launch that failed after starting something.
	//
	// AND THE JOB IT WAS BOUGHT FOR, ON ITS ROW. A pooled runner's row names a job only
	// once one starts on it, since GitHub can hand it another; but this launch started
	// nothing and its lease ends here, so no job will ever claim the row, and the one it
	// was bought for is the truth of it. What that names (the repository, the run, the
	// job) is what a job GitHub stopped offering after such a launch is read by (#911).
	if job.JobID != "" {
		l.recordJobIdentity(ctx, lease.ID, job, job.RunID)
	}
	why := explained{reason: alloc.LaunchFailedReason, withdrawn: withdrawn}
	relErr := l.release(ctx, lease, alloc.PhaseFailed, why)
	if relErr != nil {
		l.log.Warn("could not release the lease of a job that failed to start",
			"tier", l.tier, "lease", lease.ID, "error", relErr)
	}

	// THE REQUEST ID IS ALWAYS GIVEN UP; THE OBLIGATION MOVES.
	//
	// Keeping the lease in `running` after a release that did not land was worse
	// than dropping it, and in a way that does not heal. Nothing retries a
	// release from that map — the cleanup loop walks its own — and the heartbeat
	// renews the entry forever, because the lease is still open at the same
	// epoch. Meanwhile the request id is wedged: GitHub reassigns a job that
	// never started, and `assign` treats a redelivery for an id already in
	// `running` as its own work and silently swallows it, every time. The
	// advertisement counts a phantom and a drain waits its full grace for a
	// completion that cannot arrive.
	//
	// So an unsettled release parks the lease in the cleanup set, which is the
	// mechanism that already exists for exactly this — retried on its own clock,
	// backing off, and refusing a re-assignment of that id until it clears.
	// Archived as FAILED, because nothing ran: recording it as done would put a
	// lie in the history.
	//
	// UNLESS THE REQUEST HAS A NEWER LEASE. This one can have been lost while its launch
	// waited, and GitHub's redelivery bought another: what the request names now is that
	// one's, and a release of this one still owed is the reaper's.
	l.mu.Lock()

	if _, held := l.running[job.RequestID]; held && !l.runsLocked(job.RequestID, lease) {
		l.mu.Unlock()

		return false, nil
	}

	delete(l.running, job.RequestID)
	delete(l.runningJobs, job.RequestID)

	if !releaseSettled(relErr) {
		if l.cleanup == nil {
			l.cleanup = make(map[int64]*pendingCleanup)
		}

		if _, pending := l.cleanup[job.RequestID]; !pending {
			l.cleanup[job.RequestID] = &pendingCleanup{
				job: job, lease: lease, outcome: alloc.PhaseFailed, releaseOnly: true,
				failureReason: why.reason, withdrawn: why.withdrawn, registeredNone: true,
			}
		}
	}

	l.mu.Unlock()

	return false, nil
}

// settleFailedLaunch acts on what a failed launch registered, and reports whether it had
// registered a runner. An error means the ledger could not say, or could not record what
// was decided, and the caller asks again: nothing is released on it.
//
//	none     nothing can have run, and the caller releases the lease as failed.
//	idle     claimed only while it is still idle, and retired as any pool member is.
//	retiring claimed already, and retired again.
//	busy     GitHub gave it a job, so the launch did start something: it is kept, renewed,
//	         and its completion ends it.
func (l *Listener) settleFailedLaunch(ctx context.Context, lease *alloc.Lease) (bool, error) {
	member, err := l.claimFailedLaunch(ctx, lease.ID)
	if errors.Is(err, alloc.ErrLeaseNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	if member.Status != alloc.PoolRunnerBusy {
		member.Status = alloc.PoolRunnerRetiring
		l.retireMember(ctx, member, failedLaunchOutcome(member))

		// READ AGAIN, since GitHub can refuse the removal of a runner it gave a job. One that
		// is still retiring is the pool's journal's from here.
		askCtx, cancel := context.WithTimeout(ctx, l.releaseGrace)
		member, err = l.alloc.PoolRunnerByLease(askCtx, lease.ID)
		cancel()

		if errors.Is(err, alloc.ErrLeaseNotFound) {
			return true, nil
		}
		if err != nil {
			return true, fmt.Errorf("server: read a failed launch's runner after its retirement: %w", err)
		}

		l.mu.Lock()
		dropped := l.running[member.LaunchRequestID] == nil
		l.mu.Unlock()

		// UNLESS ITS LEASE IS NO LONGER RENEWED HERE: the journal renews none, and GitHub can still
		// say that the runner is busy.
		if dropped && member.Status != alloc.PoolRunnerBusy {
			return true, errRetirementUnfinished
		}
	}

	if member.Status != alloc.PoolRunnerBusy {
		return true, nil
	}

	return true, l.keepBusyLaunch(ctx, member)
}

// claimFailedLaunch reads the runner a failed launch registered, claiming it for
// retirement if no job is known to have started on it.
func (l *Listener) claimFailedLaunch(ctx context.Context, leaseID string) (alloc.PoolRunner, error) {
	askCtx, cancel := context.WithTimeout(ctx, l.releaseGrace)
	defer cancel()

	member, err := l.alloc.PoolRunnerByLease(askCtx, leaseID)
	if err != nil || member.Status != alloc.PoolRunnerIdle {
		return member, err
	}

	err = l.alloc.RetireIdlePoolRunner(askCtx, leaseID)
	if errors.Is(err, alloc.ErrConflict) {
		// A JOB STARTED ON IT between the two.
		return l.alloc.PoolRunnerByLease(askCtx, leaseID)
	}

	return member, err
}

// failedLaunchOutcome is how the lease of a failed launch that registered a runner is
// archived: failed, unless a job started on it. WITH NO REASON: the transaction that ends
// the lease is all that stands between the launch and its room, and a reason would steer
// what reads one (jobstranded.sql). The release report reads the outcome.
func failedLaunchOutcome(member alloc.PoolRunner) alloc.Phase {
	if member.Status != alloc.PoolRunnerBusy && member.ActualRequestID == 0 && member.RunID == 0 &&
		member.JobID == "" {
		return alloc.PhaseFailed
	}

	return alloc.PhaseDone
}

// keepBusyLaunch keeps the runner of a launch reported as failed that is running a job.
//
// GITHUB'S WORD THAT IT RUNS OUTRANKS THE NODE'S THAT NOTHING DID, so its machine is no
// longer taken for gone. AND ITS LEASE IS RENEWED AGAIN if a ledger outage outlasted it
// here, before the question is closed: nobody else would.
func (l *Listener) keepBusyLaunch(ctx context.Context, member alloc.PoolRunner) error {
	l.foundBusy(member.LeaseID)

	askCtx, cancel := context.WithTimeout(ctx, l.releaseGrace)
	defer cancel()

	lease, err := l.alloc.Lease(askCtx, member.LeaseID)
	if err != nil && !errors.Is(err, alloc.ErrLeaseNotFound) {
		return fmt.Errorf("server: read the lease of a failed launch's running job: %w", err)
	}

	renewed := err == nil && renewableHere(lease.Phase)
	if renewed {
		l.mu.Lock()
		// NEVER IN PLACE OF A NEWER LEASE OF THE REQUEST, which nobody else renews: the ledger
		// gave that one out because this one was over by then, so what is left is its node's.
		if held := l.running[member.LaunchRequestID]; held != nil && held.ID != lease.ID {
			renewed = false
		} else {
			l.running[member.LaunchRequestID] = lease
			// NOT COUNTED TWICE: a lease lost here can have been taken for adopted compute.
			delete(l.adopted, lease.ID)
		}
		l.mu.Unlock()
	} else if err == nil {
		// ITS NODE RENEWS IT, or its host's proof is waited for: renewed here too, a dead node's lease
		// would never expire.
		l.mu.Lock()
		if held := l.running[member.LaunchRequestID]; held != nil && held.ID == lease.ID {
			delete(l.running, member.LaunchRequestID)
			delete(l.runningJobs, member.LaunchRequestID)
			delete(l.confirmed, lease.ID)
		}
		l.mu.Unlock()
	}

	l.log.Warn("a launch reported as failed has a runner that is running a job; keeping it until that job ends",
		"tier", l.tier, "request", member.LaunchRequestID, "lease", member.LeaseID, "runner", member.RunnerName,
		"renewed_here", renewed)

	return nil
}

// renewableHere says whether a lease in this phase is this listener's to renew. A
// quarantined one waits for its host's proof, which a renewal would put off for ever, and
// one in custody or teardown is its node's.
func renewableHere(phase alloc.Phase) bool {
	switch phase {
	case alloc.PhaseAssigned, alloc.PhaseLaunching, alloc.PhaseOnline, alloc.PhaseBusy:
		return true
	default:
		return false
	}
}

// parkFailedLaunch keeps a failed launch the ledger could not answer for, so the cleanup
// loop asks again (retryFailedLaunch).
//
// THE LEASE STAYS IN `running` MEANWHILE, which is what renews it: a runner may be
// registered on it, and only the answer says whether its room can go.
func (l *Listener) parkFailedLaunch(job dispatch.Job, lease *alloc.Lease, withdrawn bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	// NOT OVER A NEWER LEASE OF THE REQUEST: the ledger gives a request a second one only once
	// the first is over, so there is nothing left to ask, and the question would take the
	// newer job's completion for its own.
	if _, held := l.running[job.RequestID]; held && !l.runsLocked(job.RequestID, lease) {
		return
	}
	// NOR OVER WHAT ANOTHER LEASE OF IT IS STILL OWED, a release that has not landed: the
	// question would take its place, and nothing would ask for that release again.
	if owed := l.cleanup[job.RequestID]; owed != nil && owed.lease != nil && owed.lease.ID != lease.ID {
		return
	}

	if l.cleanup == nil {
		l.cleanup = make(map[int64]*pendingCleanup)
	}

	entry, pending := l.cleanup[job.RequestID]
	switch {
	case !pending:
		entry = &pendingCleanup{job: job}
	case entry.retireOnly || entry.releaseOnly:
		// AN ENTRY OF ITS OWN: an attempt still inside the old one deletes that one as it ends, and
		// would take the question with it.
		own := *entry
		entry = &own
	}
	l.cleanup[job.RequestID] = entry
	// ONE MADE FOR A LEASE THAT WAS LOST names no job, and what it knew came before this answer.
	if entry.job.Result == "" && entry.job.JobID == "" {
		entry.job = job
	}
	entry.lease = lease
	entry.launchUnsettled, entry.releaseOnly, entry.retireOnly = true, false, false
	entry.outcome, entry.failureReason, entry.withdrawn = alloc.PhaseFailed, alloc.LaunchFailedReason, withdrawn

	l.wakeCleanup()
}

// retryFailedLaunch asks again what a failed launch registered.
func (l *Listener) retryFailedLaunch(ctx context.Context, entry *pendingCleanup, requestID int64) {
	l.mu.Lock()
	job, lease := entry.job, entry.lease
	l.mu.Unlock()

	registered, err := l.settleFailedLaunch(ctx, lease)
	if err != nil {
		l.failedLaunchUnread(entry, requestID, err)

		return
	}
	if !registered {
		l.releaseUnstarted(ctx, entry, job, lease)

		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	// A COMPLETION THAT ARRIVED MEANWHILE KEEPS THE ENTRY, and is settled by its own path.
	if l.cleanup[requestID] == entry && entry.job.Result == "" {
		delete(l.cleanup, requestID)
	}
}

func (l *Listener) failedLaunchUnread(entry *pendingCleanup, requestID int64, err error) {
	l.mu.Lock()
	entry.failed(time.Now(), l.retryFirst, l.retryMax)
	leaseID := entry.lease.ID
	l.mu.Unlock()

	l.log.Error("what a failed launch registered is still not known; its capacity stays held until this is retried",
		"tier", l.tier, "request", requestID, "lease", leaseID, "error", err)
}

// releaseUnstarted gives back the room of a failed launch that registered no runner.
func (l *Listener) releaseUnstarted(ctx context.Context, entry *pendingCleanup, job dispatch.Job, lease *alloc.Lease) {
	// THE JOB IT WAS BOUGHT FOR, ON ITS ROW, as launchSettled records it.
	if job.JobID != "" {
		l.recordJobIdentity(ctx, lease.ID, job, job.RunID)
	}

	l.mu.Lock()
	entry.launchUnsettled, entry.releaseOnly, entry.registeredNone = false, true, true
	entry.outcome, entry.failureReason = alloc.PhaseFailed, alloc.LaunchFailedReason
	l.forgetBacking(job.RequestID)
	l.mu.Unlock()
	// ONCE IT HAS LEFT `running`, as in launchSettled.
	l.forgetRetired(lease.ID)

	l.log.Info("a failed launch registered no runner; handing its capacity back",
		"tier", l.tier, "request", job.RequestID, "lease", lease.ID)

	if handled, settled := l.releaseParked(ctx, job.RequestID); handled && settled {
		l.settledRelease(ctx, entry)
	}
}

// completesFailedLaunch turns a failed launch's open question into its completion's, and
// reports whether this attempt is over. False leaves the completion to complete, with the
// lease as the ledger has it: the parked copy is from before the launch, so it names no
// node, and a destroy bound to none takes an absent node's silence for the machine's end.
func (l *Listener) completesFailedLaunch(ctx context.Context, job dispatch.Job) bool {
	l.mu.Lock()
	entry := l.cleanup[job.RequestID]
	if entry == nil || !entry.launchUnsettled || job.Result == "" {
		l.mu.Unlock()

		return false
	}
	// A LATER DELIVERY OWNS THE OBLIGATION, and the ledger refuses to settle this one. The next
	// attempt takes that one up.
	if entry.job.CompletionID > job.CompletionID {
		l.mu.Unlock()

		return true
	}
	entry.job = job
	parked := entry.lease
	l.mu.Unlock()

	member, lease, err := l.failedLaunchRecord(ctx, parked.ID)
	if err == nil && member != nil && lease != nil && cancelledUnstarted(job) &&
		failedLaunchOutcome(*member) == alloc.PhaseFailed {
		// NO JOB WAS EVER GIVEN TO IT: the job it was bought for was cancelled. It is retired as a
		// question's answer is, since its node has said nothing runs and would not know it.
		if _, err = l.settleFailedLaunch(ctx, parked); err == nil {
			member, lease, err = l.failedLaunchRecord(ctx, parked.ID)
		}
		if err == nil && member != nil && lease != nil && member.Status != alloc.PoolRunnerBusy {
			err = errRetirementUnfinished
		}
	}
	if err != nil {
		l.failedLaunchUnread(entry, job.RequestID, err)

		return true
	}

	// NOTHING REGISTERED, OR THE LEASE IS OVER: there is no machine to ask for, and a destroy by
	// the request could reach one bought for it since.
	if member == nil || lease == nil {
		l.releaseUnstarted(ctx, entry, job, parked)

		return true
	}

	// A JOB RAN, so the node's word that nothing did no longer holds.
	l.foundBusy(lease.ID)

	l.mu.Lock()
	defer l.mu.Unlock()

	entry.launchUnsettled, entry.lease = false, lease
	entry.outcome, entry.failureReason, entry.withdrawn = alloc.PhaseDone, "", false

	return false
}

var errRetirementUnfinished = errors.New("server: the retirement of a failed launch's runner is not finished")

// failedLaunchRecord reads what the ledger holds of a failed launch: its runner and its
// lease, each nil where there is none.
func (l *Listener) failedLaunchRecord(ctx context.Context, leaseID string) (*alloc.PoolRunner, *alloc.Lease, error) {
	askCtx, cancel := context.WithTimeout(ctx, l.releaseGrace)
	defer cancel()

	var member *alloc.PoolRunner
	row, err := l.alloc.PoolRunnerByLease(askCtx, leaseID)
	switch {
	case err == nil:
		member = &row
	case !errors.Is(err, alloc.ErrLeaseNotFound):
		return nil, nil, fmt.Errorf("server: read a failed launch's runner: %w", err)
	}

	lease, err := l.alloc.Lease(askCtx, leaseID)
	switch {
	case errors.Is(err, alloc.ErrLeaseNotFound):
		return member, nil, nil
	case err != nil:
		return nil, nil, fmt.Errorf("server: read a failed launch's lease: %w", err)
	}

	return member, lease, nil
}

// runsLocked reports whether lease is the one this listener runs request under. Caller
// holds l.mu.
func (l *Listener) runsLocked(request int64, lease *alloc.Lease) bool {
	held, ok := l.running[request]

	return ok && held.ID == lease.ID
}

// leaseFor is the lease this listener currently associates with a request, from
// wherever it is being tracked.
func (l *Listener) leaseFor(requestID int64) *alloc.Lease {
	l.mu.Lock()
	defer l.mu.Unlock()

	if lease, ok := l.running[requestID]; ok {
		return lease
	}

	if p, ok := l.acquiring[requestID]; ok {
		return p.lease
	}

	if entry, ok := l.cleanup[requestID]; ok {
		return entry.lease
	}

	return nil
}
