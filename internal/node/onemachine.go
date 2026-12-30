package node

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// A LEASE GETS ONE MACHINE, EVER. A launch sent again is the same launch: it starts nothing, ends nothing and
// registers nothing, and is answered with what the first one did. Two things rest on it: a confirmed stop is final
// for its lease, and a launch may be sent again (#2738). The control plane's half is at Plane.queueLocked.
//
// A repeat is known by this process's own memory of the launches it began, until their leases are over, and after
// a restart by the ledger: a launch marks its lease launching before anything of it is made.

// begunLaunch is one launch this process began. What the first launch answered is written before done closes and
// never after.
type begunLaunch struct {
	done   chan struct{}
	report nodeapi.StartReport
	err    error

	// stopping says a stop of its machine was asked, whatever came of it. Guarded by Runner.mu.
	stopping bool
}

// beginLaunch remembers a launch of lease, or finds the one this process began, and says whether this is the first:
// IN ONE STEP UNDER THE LOCK, for two copies may arrive at the same moment.
func (r *Runner) beginLaunch(lease string) (*begunLaunch, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if begun := r.begun[lease]; begun != nil {
		return begun, false
	}

	if r.begun == nil {
		r.begun = make(map[string]*begunLaunch)
	}

	// MAY HAVE STARTED until it says otherwise, so one that ends without an answer is never a failure.
	begun := &begunLaunch{done: make(chan struct{}), err: errMayHaveStarted(lease, errors.New("it gave no answer"))}
	r.begun[lease] = begun

	return begun, true
}

// RefuseLaunch answers a launch this node will not begin, as a draining one's, and says whether it had begun already.
// Where none had, NONE BEGINS AFTERWARDS either: a copy still on its way in is answered with the same refusal, for
// this one's answer gives the room back.
func (r *Runner) RefuseLaunch(ctx context.Context, lease string) (*nodeapi.StartReport, bool, error) {
	begun, first := r.beginLaunch(lease)
	if !first {
		report, err := r.answerOf(ctx, lease, begun)

		return report, true, err
	}
	defer close(begun.done)

	if err := r.begunBefore(ctx, lease); err != nil {
		begun.err = err

		return &nodeapi.StartReport{}, true, err
	}

	begun.err = errRefused

	return &nodeapi.StartReport{}, false, nil
}

// errRefused answers every later copy of a launch this node refused before it began.
var errRefused = errors.New("this node is draining and had already refused this launch; nothing was started")

// answerOf is what the first launch of lease answered, waited for no longer than a command is.
//
// STARTED ONLY WHILE ITS MACHINE RUNS HERE. Once a stop of it was asked, or this process let it go, it is answered
// as one that may have started: the control plane then leaves the lease to this node, and its room comes back by
// the lease's expiry and this node's inventory, or by the destroy that is already under way.
func (r *Runner) answerOf(ctx context.Context, lease string, begun *begunLaunch) (*nodeapi.StartReport, error) {
	bound := r.repeatBound
	if bound <= 0 {
		bound = nodeapi.CommandTimeout
	}

	timer := time.NewTimer(bound)
	defer timer.Stop()

	select {
	case <-begun.done:
	case <-ctx.Done():
		return &nodeapi.StartReport{}, errMayHaveStarted(lease, ctx.Err())
	case <-timer.C:
		return &nodeapi.StartReport{}, errMayHaveStarted(lease, fmt.Errorf("it is still starting after %s", bound))
	}

	report := begun.report

	if begun.err != nil {
		return &report, begun.err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if !begun.stopping && !r.unlisted.stopped[lease] {
		for request, running := range r.runningLease {
			// NOT ONE A SWEEP HAS SEEN STOPPED, whose entry waits for its destroy.
			if inst := r.running[request]; running.ID == lease && inst != nil && !r.everStopped[inst.Name] {
				return &report, nil
			}
		}
	}

	return &report, errMayHaveStarted(lease, errors.New("its machine stopped, or is no longer this process's"))
}

// begunBefore is why a launch of lease may have begun in another process of this node, or nil where none did. A
// LEDGER THAT CANNOT BE READ IS NO ANSWER, so nothing is started; a lease that is over is refused by the launch
// itself.
func (r *Runner) begunBefore(ctx context.Context, lease string) error {
	held, err := r.alloc.Lease(ctx, lease)

	// ASKED AGAIN AFTER A SHORT FAILURE, for this answer holds the lease's room until it expires.
	for _, pause := range []time.Duration{time.Second, 2 * time.Second} {
		if err == nil || errors.Is(err, alloc.ErrLeaseNotFound) {
			break
		}

		wait, cancel := context.WithTimeout(ctx, pause)
		<-wait.Done()
		cancel()

		if ctx.Err() != nil {
			return errMayHaveStarted(lease, fmt.Errorf("could not read whether it had begun: %w", err))
		}

		held, err = r.alloc.Lease(ctx, lease)
	}

	switch {
	case errors.Is(err, alloc.ErrLeaseNotFound):
		return nil
	case err != nil:
		return errMayHaveStarted(lease, fmt.Errorf("could not read whether it had begun: %w", err))
	case held.Phase == alloc.PhaseCapacity, held.Phase == alloc.PhaseAssigned:
		return nil
	default:
		return errMayHaveStarted(lease, fmt.Errorf("the ledger already has it %s", held.Phase))
	}
}

// errMayHaveStarted is the answer that gives no room back.
func errMayHaveStarted(lease string, cause error) error {
	return fmt.Errorf("%w: a launch of lease %s had already begun and may have started its machine; "+
		"nothing more was started: %w", dispatch.ErrCustody, lease, cause)
}

// stop asks the backend to end inst. EVERY STOP OF A JOB'S MACHINE GOES THROUGH HERE, so that no launch of its lease
// sent again is answered as one whose machine runs.
//
// A CONFIRMED STOP IS FINAL FOR ITS LEASE (#2655), which gets no other machine (stopConfirmed).
func (r *Runner) stop(ctx context.Context, inst *provider.Instance) (provider.Teardown, error) {
	if lease, ours := provider.LeaseOf(inst.Name); ours {
		r.mu.Lock()
		if begun := r.begun[lease]; begun != nil {
			begun.stopping = true
		}
		r.mu.Unlock()
	}

	state, err := r.provider.Destroy(ctx, inst.ID)

	if lease, ours := provider.LeaseOf(inst.Name); ours && err == nil && state == provider.TeardownStopped {
		r.stopConfirmed(lease)
	}

	return state, err
}

// forgetAtMost is how many launches one sweep asks the ledger about to forget them.
const forgetAtMost = 32

// forgetBegun forgets the launches whose leases are over, which the ledger refuses from then on. ONLY ON THE
// LEDGER'S WORD FOR THAT LEASE; the first it cannot give ends the pass, for the next sweep asks again. At most
// forgetAtMost of them, in no order, since a sweep holds up the node's other maintenance.
func (r *Runner) forgetBegun(ctx context.Context) {
	r.mu.Lock()
	open := make(map[string]bool, len(r.runningLease)+len(r.custody))

	for _, running := range r.runningLease {
		open[running.ID] = true
	}

	for lease := range r.custody {
		open[lease] = true
	}

	var ended []string

	for lease, begun := range r.begun {
		select {
		case <-begun.done:
			if !open[lease] {
				ended = append(ended, lease)
			}
		default:
		}
	}
	r.mu.Unlock()

	for _, lease := range ended[:min(len(ended), forgetAtMost)] {
		_, err := r.alloc.Lease(ctx, lease)

		switch {
		case errors.Is(err, alloc.ErrLeaseNotFound):
			r.mu.Lock()
			delete(r.begun, lease)
			r.mu.Unlock()
		case err != nil:
			return
		}
	}
}
