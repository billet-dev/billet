package nodeplane

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// What the control plane can know of a runner a host asks about. EVERY ZERO VALUE IS "CANNOT
// TELL", so a fact nobody set keeps the machine.

// runnerAsker is which host asks, since what is proof enough depends on it.
type runnerAsker int

const (
	_ runnerAsker = iota
	// askerAdopted holds a machine that is running normally, which it took over from a process that
	// is gone. It must be surer than one that found a machine again after its lease was quarantined:
	// "GitHub has no such runner" is no proof here.
	askerAdopted

	runnerAskers
)

// runnerHold is whether the machine is kept for debugging.
type runnerHold int

const (
	_ runnerHold = iota
	holdNone
	holdOpen

	runnerHolds
)

// githubWord is what GitHub says of the runner now.
type githubWord int

const (
	// Zero is not asked, a failure, no answer in time, or a runner that is not this lease's.
	_ githubWord = iota
	githubBusy
	githubIdle
	// githubNone is that it lists no such runner.
	githubNone

	githubWords
)

type runnerFacts struct {
	asker runnerAsker
	// ended is that the ledger holds the proof that this lease's own runner is over: a completion
	// that named it, or its removal accepted by GitHub.
	ended bool
	// started is that the pool's row has it running a job GitHub named, while the only proof is its
	// removal. GitHub refuses to remove a runner that has a job, so one of the two is wrong.
	started bool
	hold    runnerHold
	github  githubWord
}

// answer is what a host is told of the runner in its machine. OVER ENDS THE MACHINE, so it takes
// the ledger's proof, GitHub not contradicting it, and a debugging hold known not to want it.
func (f runnerFacts) answer() string {
	switch {
	case f.github == githubBusy:
		return nodeapi.RunnerEndedWorking
	case f.hold == holdOpen:
		return nodeapi.RunnerEndedHeld
	case f.asker == askerAdopted && f.ended && !f.started && f.hold == holdNone &&
		(f.github == githubIdle || f.github == githubNone):
		return nodeapi.RunnerEndedOver
	default:
		return nodeapi.RunnerEndedUnknown
	}
}

const (
	// runnerAskWait bounds asking GitHub about one runner. The node's other
	// teardowns wait behind the pass that asks.
	runnerAskWait = 15 * time.Second
	// holdDecisionWait is how long after a completion a tier that holds failed jobs' machines may
	// still be about to open the hold: the completion is recorded first, and a control plane that
	// stopped between the two opens it when it is back.
	holdDecisionWait = 10 * time.Minute
)

// RunnerEndStore keeps the proof that a lease's own runner is over. Asked of the lease store as
// LeaseHoldStore is; with a store that keeps none, no runner is ever proved over.
type RunnerEndStore interface {
	RecordRunnerEnd(ctx context.Context, leaseID, cause string, runnerID int64) error
	RunnerEndOf(ctx context.Context, leaseID string) (alloc.RunnerEnd, error)
}

// The allocator keeps them; this fails the build if it ever stops.
var _ RunnerEndStore = (*alloc.Allocator)(nil)

// recordRemoved records a removal GitHub accepted, zero being a runner it did not list, which
// proves nothing. A write that fails leaves the runner unproved, which keeps its machine.
func (h *handler) recordRemoved(ctx context.Context, leaseID string, removed int64) {
	ends, ok := h.store.(RunnerEndStore)
	if !ok || removed <= 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if err := ends.RecordRunnerEnd(ctx, leaseID, alloc.RunnerRemoved, removed); err != nil {
		h.log.Warn("could not record that GitHub removed a lease's runner", "lease", leaseID,
			"runner_id", removed, "error", err)
	}
}

// runnerEnded answers whether the runner in a machine a node adopted is over (#2665). It reads
// only: the node ends the machine, on two such answers, through the teardown it already has.
func (h *handler) runnerEnded(w http.ResponseWriter, r *http.Request) {
	leaseID := r.PathValue("lease")

	pool, hasPool := h.store.(poolRunnerStore)
	ends, hasEnds := h.store.(RunnerEndStore)
	if !hasPool || !hasEnds {
		writeJSON(w, http.StatusOK, nodeapi.RunnerEndedResponse{State: nodeapi.RunnerEndedUnknown})

		return
	}

	end, err := ends.RunnerEndOf(r.Context(), leaseID)
	if err != nil {
		writeStoreErr(w, err)

		return
	}

	// GITHUB IS NOT ASKED ABOUT A RUNNER WITH NO PROOF, which is every job that is simply running:
	// nothing it could say would end the machine.
	if !end.Proved() {
		writeJSON(w, http.StatusOK, nodeapi.RunnerEndedResponse{State: nodeapi.RunnerEndedUnknown})

		return
	}

	lease, err := h.store.Lease(r.Context(), leaseID)
	if err != nil {
		writeStoreErr(w, err)

		return
	}

	if lease == nil || lease.Node != r.PathValue("node") {
		writeErr(w, http.StatusConflict, nodeapi.CodeRefused, "this node does not hold the lease")

		return
	}

	hold, err := h.holdOf(r.Context(), lease, end)
	if err != nil {
		writeStoreErr(w, err)

		return
	}

	binding, err := pool.PoolRunnerByLease(r.Context(), leaseID)
	if err != nil && !errors.Is(err, alloc.ErrLeaseNotFound) {
		writeStoreErr(w, err)

		return
	}

	started := end.Cause == alloc.RunnerRemoved && binding.Status == alloc.PoolRunnerBusy &&
		(binding.ActualRequestID != 0 || binding.RunID != 0 || binding.JobID != "")

	// NOTHING GITHUB SAYS ENDS A HELD MACHINE, and a hold can last for hours.
	if hold == holdOpen {
		writeJSON(w, http.StatusOK, nodeapi.RunnerEndedResponse{State: nodeapi.RunnerEndedHeld})

		return
	}

	word, err := h.githubWordOn(r.Context(), pool, lease, binding, end)
	if err != nil {
		h.log.Warn("a runner is proved over, but GitHub gave no word on that runner; its machine is kept "+
			"until it does", "lease", leaseID, "cause", end.Cause, "error", err)
	}

	// THE HOLD AGAIN, since asking GitHub takes seconds and one may have opened meanwhile. The one
	// moment left is between this answer and the node's withdrawal, which reads no hold.
	hold, err = h.holdOf(r.Context(), lease, end)
	if err != nil {
		writeStoreErr(w, err)

		return
	}

	answer := nodeapi.RunnerEndedResponse{
		State: runnerFacts{
			asker: askerAdopted, ended: true, started: started, hold: hold, github: word,
		}.answer(),
	}
	if answer.State == nodeapi.RunnerEndedOver {
		answer.Cause = end.Cause
	}

	writeJSON(w, http.StatusOK, answer)
}

// holdOf says whether a lease's machine is kept for debugging, and cannot tell while its tier may
// still be about to open a hold, or from a store that keeps none.
func (h *handler) holdOf(ctx context.Context, lease *alloc.Lease, end alloc.RunnerEnd) (runnerHold, error) {
	holds, ok := h.store.(LeaseHoldStore)
	if !ok {
		return 0, nil
	}

	hold, err := holds.LeaseHoldOf(ctx, lease.ID)

	switch {
	case err == nil && hold.Holding() && time.Now().Before(hold.Until):
		return holdOpen, nil
	case err == nil:
		return holdNone, nil
	case !errors.Is(err, alloc.ErrLeaseNotFound):
		return 0, err
	}

	// A tier no longer declared may have been one that holds.
	if tier, known := h.plane.tierFor(lease.Tier); (!known || tier.HoldDuration() > 0) &&
		(end.At.IsZero() || time.Since(end.At) < holdDecisionWait) {
		return 0, nil
	}

	return holdNone, nil
}

// githubWordOn asks GitHub what a lease's runner is doing. It answers nothing for a runner whose
// id is not the one the proof or the pool's row names.
func (h *handler) githubWordOn(ctx context.Context, pool poolRunnerStore, lease *alloc.Lease,
	binding alloc.PoolRunner, end alloc.RunnerEnd,
) (githubWord, error) {
	// TWO IDS ARE TWO RUNNERS, and one GitHub no longer lists has none to compare.
	if end.RunnerID != 0 && binding.RunnerID != 0 && end.RunnerID != binding.RunnerID {
		return 0, errors.New("nodeplane: the proof and the pool's row name two runners")
	}

	name := binding.RunnerName
	if name == "" {
		name = provider.InstanceName(lease.ID)
	}

	target, err := pool.LeaseGitHubTarget(ctx, lease.ID)
	if err != nil {
		return 0, err
	}

	src, err := h.jitForRunner(lease.Tier, target, binding.GitHubTarget)
	if err != nil {
		return 0, err
	}

	ctx, cancel := context.WithTimeout(ctx, runnerAskWait)
	defer cancel()

	runner, err := src.RecoverRunner(ctx, name)

	switch {
	case err != nil:
		return 0, err
	case !runner.Present:
		return githubNone, nil
	case runner.Busy:
		return githubBusy, nil
	case end.RunnerID != 0 && runner.RunnerID != end.RunnerID,
		binding.RunnerID != 0 && runner.RunnerID != binding.RunnerID:
		return 0, errors.New("nodeplane: GitHub lists a runner of this name under another id")
	default:
		return githubIdle, nil
	}
}
