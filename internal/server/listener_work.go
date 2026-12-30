package server

import (
	"cmp"
	"iter"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
)

// workID names what one piece of work is for: a lease, never a request, which two leases can have.
type workID string

// commandID names a destroy that is out to a node, by all the command and the node's list of what it
// runs carry. It does not convert to a workID.
type commandID struct {
	request int64
	node    string
}

// delivered says whether GitHub said this job ended. A message can say it with no result.
func delivered(job dispatch.Job) bool {
	return job.Result != "" || job.CompletionID != 0
}

// take keeps a completion an entry is told of. A LEASE RUNS ONE JOB, so one already kept is the same
// one, and a later copy only fills in what it lacked, as the ledger's does (toldAgain).
func (p *pendingCleanup) take(job dispatch.Job) {
	if !delivered(job) {
		return
	}
	kept := &p.job
	if !delivered(*kept) {
		*kept = job

		return
	}
	if job.JobID != "" && kept.JobID != "" && job.JobID != kept.JobID {
		return
	}
	kept.RunID = cmp.Or(kept.RunID, job.RunID)
	kept.Result = cmp.Or(kept.Result, job.Result)
	kept.JobID = cmp.Or(kept.JobID, job.JobID)
	kept.Owner = cmp.Or(kept.Owner, job.Owner)
	kept.Repository = cmp.Or(kept.Repository, job.Repository)
	kept.WorkflowRef = cmp.Or(kept.WorkflowRef, job.WorkflowRef)
	kept.Event = cmp.Or(kept.Event, job.Event)
}

// Everything below is called with l.mu held.

// work is what is owed for one lease, nil for nothing.
func (l *Listener) work(id workID) *pendingCleanup {
	return l.cleanup[id]
}

// owedUnder is anything at all still owed under a request, whichever lease it is for, nil for nothing.
// It is what decides whether the request may be used again.
func (l *Listener) owedUnder(requestID int64) *pendingCleanup {
	for _, entry := range l.cleanup {
		if entry.job.RequestID == requestID {
			return entry
		}
	}

	return nil
}

func (l *Listener) keepWork(id workID, entry *pendingCleanup) {
	if l.cleanup == nil {
		l.cleanup = make(map[workID]*pendingCleanup)
	}
	l.cleanup[id] = entry
}

func (l *Listener) dropWork(id workID) {
	delete(l.cleanup, id)
}

// dropSettled drops work settled with job, UNLESS ITS COMPLETION CAME MEANWHILE: that one has a row of
// its own still owed, and the next attempt settles it.
func (l *Listener) dropSettled(id workID, job dispatch.Job) {
	if entry := l.work(id); entry != nil && delivered(entry.job) && !delivered(job) {
		return
	}
	l.dropWork(id)
}

// toldOf gives an entry the completion that came for its lease.
func (l *Listener) toldOf(entry *pendingCleanup, job dispatch.Job) {
	entry.take(job)
	// A JOB RAN ON WHAT A FAILED LAUNCH STARTED, so its node's word that nothing did no longer
	// holds, for a retirement of it under way too.
	if entry.launchUnsettled && entry.lease != nil {
		delete(l.gone, entry.lease.ID)
	}
}

// allWork is everything owed, in no order.
func (l *Listener) allWork() iter.Seq2[workID, *pendingCleanup] {
	return func(yield func(workID, *pendingCleanup) bool) {
		for id, entry := range l.cleanup {
			if !yield(id, entry) {
				return
			}
		}
	}
}

// runningFor is the lease held under a request where it is this work's, nil for another's.
func (l *Listener) runningFor(id workID, requestID int64) *alloc.Lease {
	if held := l.running[requestID]; held != nil && held.ID == string(id) {
		return held
	}

	return nil
}

// promiseFor is the promise made for a request where it is this work's, nil for another's.
func (l *Listener) promiseFor(id workID, requestID int64) *promise {
	if p := l.acquiring[requestID]; p != nil && p.lease != nil && p.lease.ID == string(id) {
		return p
	}

	return nil
}

// stopHolding stops this listener's hold on this work's lease, never on another with its request.
func (l *Listener) stopHolding(id workID, requestID int64) {
	if l.runningFor(id, requestID) != nil {
		delete(l.running, requestID)
		delete(l.runningJobs, requestID)
	}
}

// attemptOut says whether the cleanup loop has an attempt at this work running beside it.
func (l *Listener) attemptOut(id workID) bool {
	return l.attempting[id]
}

func (l *Listener) beginAttempt(id workID) {
	l.attempting[id] = true
}

func (l *Listener) dropAttempt(id workID) {
	delete(l.attempting, id)
}

// destroyUnderWay says whether this work's own destroy is being tried.
func (l *Listener) destroyUnderWay(id workID) bool {
	return l.destroying[id]
}

func (l *Listener) beginDestroy(id workID) {
	l.destroying[id] = true
}

func (l *Listener) endDestroy(id workID) {
	delete(l.destroying, id)
}

// releaseOut says whether the release of this lease is being written without the lock. The
// ledger can say the lease is over before this listener does, and what is left of it is that release's.
func (l *Listener) releaseOut(leaseID string) bool {
	return l.releasingWork[workID(leaseID)]
}

func (l *Listener) beginRelease(id workID) {
	if l.releasingWork == nil {
		l.releasingWork = make(map[workID]bool)
	}
	l.releasingWork[id] = true
}

func (l *Listener) endRelease(id workID) {
	delete(l.releasingWork, id)
}

// sendCommand marks a destroy as out, false where one with the same request is out to the same node:
// the node could take either for the other.
func (l *Listener) sendCommand(id commandID) bool {
	if l.commands[id] {
		return false
	}
	if l.commands == nil {
		l.commands = make(map[commandID]bool)
	}
	l.commands[id] = true

	return true
}

func (l *Listener) endCommand(id commandID) {
	delete(l.commands, id)
}
