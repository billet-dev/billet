package server

import (
	"context"
	"errors"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
)

// runnerEndWait bounds the write of a runner's end, which goes on past its caller's: GitHub has
// accepted the DELETE or sent the completion by then, and may not say so again.
const runnerEndWait = 5 * time.Second

// recordRunnerEnd records the proof that a lease's own runner is over, which is what a node
// process holding its machine for a crashed one ends it on (#2665). A failure leaves the lease
// with no proof, and so its machine running, as before there was one.
func (l *Listener) recordRunnerEnd(ctx context.Context, leaseID, cause string, runnerID int64) {
	if l.alloc == nil || leaseID == "" {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runnerEndWait)
	defer cancel()

	if err := l.alloc.RecordRunnerEnd(ctx, leaseID, cause, runnerID); err != nil {
		l.log.Warn("could not record that a lease's runner is over; if the process that launched its "+
			"machine is gone, the machine is ended only when it exits by itself",
			"tier", l.tier, "lease", leaseID, "cause", cause, "error", err)
	}
}

// recordCompletedRunner records that the runner a completion names is over, on the lease that name
// encodes. GITHUB MAY REGISTER A RUNNER UNDER ANOTHER NAME THAN IT WAS ASKED FOR, so a name the pool
// has on another lease proves nothing of this one, and neither does a pool that cannot be read.
func (l *Listener) recordCompletedRunner(ctx context.Context, leaseID string, job dispatch.Job) {
	read, cancel := context.WithTimeout(context.WithoutCancel(ctx), runnerEndWait)
	defer cancel()

	member, err := l.alloc.PoolRunnerByName(read, job.RunnerName)

	switch {
	case errors.Is(err, alloc.ErrLeaseNotFound):
	case err != nil:
		l.log.Warn("could not read which lease a finished job's runner belongs to; it is not recorded as over",
			"tier", l.tier, "lease", leaseID, "error", err)

		return
	case member.LeaseID != leaseID:
		l.log.Warn("a finished job's runner has one lease's name and is registered for another; neither is "+
			"recorded as over", "tier", l.tier, "lease", leaseID, "registered_for", member.LeaseID)

		return
	}

	l.recordRunnerEnd(ctx, leaseID, alloc.RunnerCompleted, max(job.RunnerID, 0))
}

// recordRemoved records a removal GitHub accepted. Zero is a runner it did not list, which
// proves nothing.
func (l *Listener) recordRemoved(ctx context.Context, leaseID string, removed int64) {
	if removed > 0 {
		l.recordRunnerEnd(ctx, leaseID, alloc.RunnerRemoved, removed)
	}
}

// runnersLease is the lease a runner was registered for: its pool row's, or the one its name
// encodes. Never one found by a request number.
func runnersLease(binding alloc.PoolRunner, name string) string {
	if binding.LeaseID != "" {
		return binding.LeaseID
	}

	leaseID, _ := provider.LeaseOf(name)

	return leaseID
}
