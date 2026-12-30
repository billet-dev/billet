package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
)

// staleSurplusWarning is how long runners past a count that may be old are kept before the log
// names them.
const staleSurplusWarning = 10 * time.Minute

// errSharedRequest means a destroy was not sent because a node tells its machines apart by request,
// and another open lease has this one where the destroy would go.
var errSharedRequest = errors.New("server: another open lease has this request")

// errUnplaced means a lease that may have a machine names no node, so nothing can say it is gone.
var errUnplaced = errors.New("server: a lease that may have a machine is on no node the ledger knows")

// runnerOf is a lease's runner as the ledger has it, by its row or, without one, by the name every
// lease's runner has, and the GitHub target it was registered on.
func (l *Listener) runnerOf(ctx context.Context, lease *alloc.Lease) (alloc.PoolRunner, error) {
	runner, err := l.alloc.PoolRunnerByLease(ctx, lease.ID)
	if errors.Is(err, alloc.ErrLeaseNotFound) {
		runner, err = alloc.PoolRunner{LeaseID: lease.ID, RunnerName: provider.InstanceName(lease.ID)}, nil
	}
	if err != nil {
		return runner, fmt.Errorf("server: read the runner of lease %s: %w", lease.ID, err)
	}
	if runner.GitHubTarget != "" || l.registries == nil {
		return runner, nil
	}

	registration, err := l.alloc.LeaseRegistration(ctx, lease.ID)
	if err != nil && !errors.Is(err, alloc.ErrLeaseNotFound) {
		return runner, fmt.Errorf("server: read where the runner of lease %s is registered: %w", lease.ID, err)
	}
	runner.GitHubTarget = registration.Owner

	return runner, nil
}

// besideAnother says whether a completion names one lease while this listener holds another with its
// request.
func (l *Listener) besideAnother(job dispatch.Job) bool {
	named := namedLease(job)
	if named == "" {
		return false
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	held := l.running[job.RequestID]

	return held != nil && held.ID != "" && held.ID != named
}

// namedLease is the lease whose runner a completion names, empty for one that names none of billet's.
func namedLease(job dispatch.Job) string {
	leaseID, _ := provider.LeaseOf(job.RunnerName)

	return leaseID
}

// openLease reads a lease, false for one that is over.
func (l *Listener) openLease(ctx context.Context, leaseID string) (*alloc.Lease, bool, error) {
	if l.alloc == nil {
		return nil, false, nil
	}

	lease, err := l.alloc.Lease(ctx, leaseID)
	if errors.Is(err, alloc.ErrLeaseNotFound) {
		return nil, false, nil
	}

	return lease, err == nil, err
}

// leaseToEnd is the lease a completion ends and the outcome it settles on, nil once the completion has
// been dealt with here. One this listener does not hold is read by its id, and its request is never
// looked up, since that can be another lease's.
func (l *Listener) leaseToEnd(ctx context.Context, id workID, job dispatch.Job) (*alloc.Lease, alloc.Phase, bool) {
	lease, outcome, _ := l.completionRelease(id, job.RequestID)
	if lease != nil || l.alloc == nil {
		return lease, outcome, true
	}

	lease, isOpen, err := l.openLease(ctx, string(id))
	if err != nil {
		l.log.Error("could not read the lease a finished job ran on; nothing is destroyed and it is "+
			"read again", "tier", l.tier, "request", job.RequestID, "lease", string(id), "error", err)
		l.askAgain(id, job)

		return nil, "", false
	}
	if !isOpen {
		l.settleCompletion(ctx, id, job)

		return nil, "", false
	}

	return lease, alloc.PhaseDone, true
}

// releaseAdvice is what an operator does about a lease nothing else will end, once it can be done.
const releaseAdvice = "billet leases release <lease> --force, once its lease is held or quarantined"

// describeLeases names leases for a log line or an error.
func describeLeases(open []alloc.OpenLease) string {
	said := make([]string, 0, len(open))
	for i := range open {
		node := open[i].Node
		if node == "" {
			node = "no node yet"
		}
		said = append(said, fmt.Sprintf("%s (%s, %s, on %s)", open[i].ID, open[i].Tier, open[i].Phase, node))
	}

	return strings.Join(said, "; ")
}

// askAgain keeps a completion whose lease could not be read, for the cleanup loop's next pass.
func (l *Listener) askAgain(id workID, job dispatch.Job) {
	l.mu.Lock()
	defer l.mu.Unlock()

	entry := l.work(id)
	if entry == nil {
		entry = &pendingCleanup{job: job}
		l.keepWork(id, entry)
	}
	entry.failed(time.Now(), l.retryFirst, l.retryMax)
}

// errLeaseOver means the lease to end is over by the ledger, and nothing was asked for it.
var errLeaseOver = errors.New("server: the lease is over")

// settleOver ends a completion whose lease is over.
func (l *Listener) settleOver(ctx context.Context, id workID, job dispatch.Job, lease *alloc.Lease) {
	l.dropRunning(job.RequestID, lease.ID)
	l.settleCompletion(ctx, id, job)
}

// dropRunning stops this listener's renewal of one lease, never of another with its request.
func (l *Listener) dropRunning(requestID int64, leaseID string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if held := l.running[requestID]; held != nil && held.ID == leaseID {
		delete(l.running, requestID)
		delete(l.runningJobs, requestID)
	}
}

// placed is a lease with the node it is on, read again by its id where the copy in hand names none.
//
// THE NODE ALONE IS TAKEN: a lease quarantined since has a newer epoch, and a release at the one in
// hand is refused and settled as a quarantine's is. One over by now is errLeaseOver.
func (l *Listener) placed(ctx context.Context, lease *alloc.Lease) (*alloc.Lease, error) {
	if l.alloc == nil || lease == nil || lease.ID == "" || lease.Node != "" {
		return lease, nil
	}

	current, isOpen, err := l.openLease(ctx, lease.ID)
	if err != nil {
		return nil, fmt.Errorf("server: read which node lease %s is on: %w", lease.ID, err)
	}
	if !isOpen {
		return nil, fmt.Errorf("%w: %s", errLeaseOver, lease.ID)
	}
	if current.Node == "" {
		if current.Phase != alloc.PhaseCapacity && current.Phase != alloc.PhaseAssigned {
			return nil, fmt.Errorf("%w: lease %s is %s (%s)", errUnplaced, lease.ID, current.Phase, releaseAdvice)
		}

		return lease, nil
	}

	placed := *lease
	placed.Node = current.Node

	return &placed, nil
}

// endCompute destroys one lease's machine, through the node its lease names.
//
// NEVER BY A REQUEST SOMETHING ELSE ANSWERS TO. The command carries only the request, and so does a
// node's record of what it runs, so it is sent only where no other open lease has it. Without a node
// to name, no machine was started, since a node is recorded before anything runs there; the
// request is then asked of whoever has it, and only while no other open lease does.
func (l *Listener) endCompute(ctx context.Context, job dispatch.Job, lease *alloc.Lease,
	outcome alloc.Phase, authority dispatch.CacheAuthority,
) error {
	// ONE THAT IS OVER AND NAMES NO NODE ran nowhere, so nothing is asked of any (placed). One that
	// names its node is still asked of that node alone, which can count its job as running when no sweep
	// would end it, and whose commands the plane keeps in order (dispatchBound).
	lease, err := l.placed(ctx, lease)
	if err != nil {
		return err
	}

	runner, bound := l.runner.(dispatch.BoundCompletionAwareRunner)
	bound = bound && lease != nil && lease.ID != "" && lease.Node != ""

	others, err := l.othersOf(ctx, job.RequestID, lease)
	if err != nil {
		return err
	}
	if bound {
		others = onNode(others, lease.Node)
	}
	if len(others) > 0 {
		if lease == nil || lease.ID == "" {
			return nil
		}
		// ONE THAT IS OVER is not ended where its request is another's now.
		if _, isOpen, err := l.openLease(ctx, lease.ID); err != nil {
			return err
		} else if !isOpen {
			return fmt.Errorf("%w: %s", errLeaseOver, lease.ID)
		}

		return fmt.Errorf("%w: lease %s's machine was not ended, since request %d is also that of %s; it "+
			"is ended once they are over (%s)", errSharedRequest, lease.ID, job.RequestID,
			describeLeases(others), releaseAdvice)
	}

	if bound {
		command := commandID{request: job.RequestID, node: lease.Node}
		l.mu.Lock()
		sent := l.sendCommand(command)
		l.mu.Unlock()
		if !sent {
			return fmt.Errorf("%w: another destroy for request %d is out to %s", errSharedRequest, job.RequestID, lease.Node)
		}
		defer func() {
			l.mu.Lock()
			l.endCommand(command)
			l.mu.Unlock()
		}()

		return runner.DestroyCompletedBound(
			ctx, job.RequestID, job.Result, lease.ID, lease.Node, lease.Epoch, outcome, authority)
	}
	if runner, ok := l.runner.(dispatch.CompletionAwareRunner); ok && job.Result != "" {
		return runner.DestroyCompleted(ctx, job.RequestID, job.Result, authority)
	}

	return l.runner.Destroy(ctx, job.RequestID)
}

// othersOf is every other open lease that has a request.
func (l *Listener) othersOf(ctx context.Context, requestID int64, lease *alloc.Lease) ([]alloc.OpenLease, error) {
	if l.alloc == nil {
		return nil, nil
	}

	open, err := l.alloc.OpenLeasesOfRequest(ctx, requestID)
	if err != nil {
		return nil, fmt.Errorf("server: read who else has request %d before destroying by it: %w", requestID, err)
	}

	others := open[:0]
	for i := range open {
		if lease == nil || open[i].ID != lease.ID {
			others = append(others, open[i])
		}
	}

	return others, nil
}

// onNode is the leases a command to one node could reach: those on it, and those on none yet.
func onNode(open []alloc.OpenLease, node string) []alloc.OpenLease {
	var here []alloc.OpenLease
	for i := range open {
		if open[i].Node == node || open[i].Node == "" {
			here = append(here, open[i])
		}
	}

	return here
}

// keepsStaleSurplus says whether runners past the count are kept because the count is from before
// the newest message, which may have assigned the job one of them is for. They are retired by the
// next message with statistics or the next session, and named once if neither comes.
func (l *Listener) keepsStaleSurplus(surplus int) bool {
	if !l.observedStale {
		l.staleSurplusSince = time.Time{}

		return false
	}

	now := l.clock()
	switch {
	case l.staleSurplusSince.IsZero():
		l.staleSurplusSince, l.staleSurplusSaid = now, false
	case !l.staleSurplusSaid && now.Sub(l.staleSurplusSince) >= staleSurplusWarning:
		l.staleSurplusSaid = true
		l.log.Warn("GitHub's last messages carried no count of this tier's jobs, so runners past the count "+
			"before them are kept; the next message with a count or the next session settles it",
			"tier", l.tier, "runners", surplus, "since", l.staleSurplusSince)
	}

	return true
}
