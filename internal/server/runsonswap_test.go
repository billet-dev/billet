package server

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/state"
)

// These are #2376: two tiers swap runs_on with work in flight.
const (
	swapA = "a-small"
	swapB = "b-large"
	setX  = 101
	setY  = 102
)

// swapNodes launches as launchLog does and records each destroy's request.
type swapNodes struct {
	launchLog

	mu        sync.Mutex
	destroyed []int64
}

func (n *swapNodes) Destroy(_ context.Context, requestID int64) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.destroyed = append(n.destroyed, requestID)

	return nil
}

func (n *swapNodes) destroys() []int64 {
	n.mu.Lock()
	defer n.mu.Unlock()

	return append([]int64(nil), n.destroyed...)
}

// swapStage is a runs_on swap with work in flight: tier A launched one runner on set X, which the
// node plane recorded on its lease, and since the swap tier B's listener serves set X and tier A's
// serves set Y. Both of the swap's listeners share the control plane's handoffs.
type swapStage struct {
	a      *alloc.Allocator
	db     *state.DB
	b      *Listener
	after  *Listener
	runner alloc.PoolRunner
	nodes  *swapNodes
}

// stageSwap stages the swap with the runner's lease recording set (0 records none) under owner.
func stageSwap(t *testing.T, set int64, owner string) *swapStage {
	t.Helper()

	db := openState(t)
	tiers := []config.Tier{tierOf(swapA, 2), tierOf(swapB, 4)}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, tiers)
	if err != nil {
		t.Fatal(err)
	}

	registerHost(t, a)

	nodes := &swapNodes{}
	srv := New(a, nil, tiers, "swap-test", slog.New(slog.DiscardHandler), WithNodeRunner(nodes),
		WithCompletionLedger(db))

	before := NewListener(a, swapA, &fakeSession{}, append(srv.listenerOpts(nil), WithScaleSetID(setX))...)
	if err := before.reconcilePool(t.Context(), 1); err != nil {
		t.Fatalf("tier A's reconcile on set X: %v", err)
	}

	runners, err := a.PoolRunners(t.Context(), swapA)
	if err != nil || len(runners) != 1 {
		t.Fatalf("tier A's pool is %+v, %v; want its one runner", runners, err)
	}

	lease, err := a.Lease(t.Context(), runners[0].LeaseID)
	if err != nil {
		t.Fatalf("read tier A's lease: %v", err)
	}

	if owner != "" {
		if err := a.RecordLeaseGitHubTarget(t.Context(), lease.ID, lease.Epoch, owner); err != nil {
			t.Fatalf("record the owner tier A's runner was minted under: %v", err)
		}
	}

	if set != 0 {
		if err := a.RecordLeaseScaleSet(t.Context(), lease.ID, lease.Epoch, set); err != nil {
			t.Fatalf("record the set tier A's runner was minted on: %v", err)
		}
	}

	st := &swapStage{a: a, db: db, runner: runners[0], nodes: nodes,
		b: NewListener(a, swapB, &fakeSession{}, append(srv.listenerOpts(nil), WithScaleSetID(setX))...),
		after: NewListener(a, swapA, &fakeSession{},
			append(srv.listenerOpts(nil), WithScaleSetID(setY))...)}
	srv.handoffs.join(st.after)

	return st
}

// released reports whether a lease is closed, which the allocator answers as a lease it holds no
// open record of; any other answer fails the test.
func released(t *testing.T, a *alloc.Allocator, leaseID string) bool {
	t.Helper()

	lease, err := a.Lease(t.Context(), leaseID)
	switch {
	case errors.Is(err, alloc.ErrLeaseNotFound) && strings.Contains(err.Error(), "already done"):
		return true
	case err != nil:
		t.Fatalf("read lease %s: %v", leaseID, err)
	}

	return lease.Phase == alloc.PhaseDone
}

// bind binds tier A's runner to the job it took before the swap.
func (st *swapStage) bind(t *testing.T) {
	t.Helper()

	if _, err := st.a.StartPoolRunner(t.Context(), st.runner.LeaseID, swapA, 4242, st.runner.RunnerName, 22, 9,
		"J-x", alloc.JobIdentity{}); err != nil {
		t.Fatalf("bind tier A's runner to its job before the swap: %v", err)
	}
}

// completion is tier A's runner's completion of J-x, as set X's session says it.
func (st *swapStage) completion() *Message {
	return &Message{MessageID: 7, Statistics: &Statistics{TotalAssignedJobs: 0},
		Completed: []dispatch.Job{{RunnerID: 4242, RunnerName: st.runner.RunnerName, JobID: "J-x", RunID: 9,
			RequestID: 22, Result: "Succeeded"}}}
}

// A RUNS_ON SWAP WITH A RUNNER IN FLIGHT DOES NOT STOP THE CONTROL PLANE (#2376). GitHub routes set X's
// work to the runners registered on set X, among them the one tier A launched before the swap, and
// says so on set X's session, which tier B's listener now holds. Its start is bound to its job under
// tier A, which keeps its lease, and tier B takes nothing of it.
func TestAStartOfTheSwappedTiersRunnerIsBoundUnderItsOwnTier(t *testing.T) {
	t.Parallel()

	st := stageSwap(t, setX, "")

	if err := st.b.handle(t.Context(), &Message{MessageID: 1, Statistics: &Statistics{TotalAssignedJobs: 1},
		Started: []dispatch.Job{{RunnerID: 4242, RunnerName: st.runner.RunnerName, JobID: "J-x", RunID: 9}}}); err != nil {
		t.Fatalf("tier B's listener answered the start of tier A's runner on its set with %v", err)
	}

	member, err := st.a.PoolRunnerByName(t.Context(), st.runner.RunnerName)
	if err != nil || member.Tier != swapA || member.Status != alloc.PoolRunnerBusy || member.JobID != "J-x" {
		t.Fatalf("tier A's runner is %+v, %v; want it busy with J-x under tier A", member, err)
	}

	// TIER A'S RUNNER RUNS THE JOB GITHUB COUNTS, SO TIER B BUYS NOTHING FOR IT, and still publishes it
	// waiting: another tier's runner lowers a purchase, never the demand a drain trusts, which moves
	// with this tier's release generation alone.
	if own, err := st.a.PoolRunners(t.Context(), swapB); err != nil || len(own) != 0 {
		t.Fatalf("tier B's pool is %+v, %v; want nothing bought for the job tier A's runner runs", own, err)
	}

	st.b.mu.Lock()
	waiting, known := st.b.waitingFor, st.b.demandKnown
	st.b.mu.Unlock()

	if !known || waiting != 1 {
		t.Fatalf("tier B publishes %d waiting (known %t); want the job counted as its own demand still", waiting, known)
	}
}

// AND ITS COMPLETION IS TIER A'S TO SETTLE (#2376): tier B records it under tier A and the runner's
// own launch request, with the lease it releases, and tier A's listener adopts it and destroys and
// releases the lease as its own, the one renewer of it. Once GitHub has tier B's acknowledgement and
// tier A has settled it, nothing of it is left.
func TestACompletionOfTheSwappedTiersRunnerIsSettledByItsOwnTier(t *testing.T) {
	t.Parallel()

	st := stageSwap(t, setX, "")
	st.bind(t)

	if err := st.b.handle(t.Context(), st.completion()); err != nil {
		t.Fatalf("tier B's listener answered the completion of tier A's runner on its set with %v", err)
	}

	handed, err := st.db.PendingCompletions(t.Context(), swapA)
	if err != nil || len(handed) != 1 || handed[0].RequestID != st.runner.LaunchRequestID ||
		handed[0].LeaseID != st.runner.LeaseID || handed[0].Result != "Succeeded" || !handed[0].Acknowledged {
		t.Fatalf("tier A's pending completions are %+v, %v; want tier B's hand-over, acknowledged, keyed by the "+
			"runner's launch request %d", handed, err, st.runner.LaunchRequestID)
	}

	if own, err := st.db.PendingCompletions(t.Context(), swapB); err != nil || len(own) != 0 {
		t.Fatalf("tier B's pending completions are %+v, %v; want none of its own", own, err)
	}

	st.after.retryCleanup(t.Context())

	if !released(t, st.a, st.runner.LeaseID) {
		t.Fatal("tier A's lease is still open; want it released by tier A's listener")
	}

	if destroyed := st.nodes.destroys(); len(destroyed) != 1 || destroyed[0] != st.runner.LaunchRequestID {
		t.Fatalf("destroyed %v; want tier A's one, by its runner's launch request %d", destroyed,
			st.runner.LaunchRequestID)
	}

	if left, err := st.db.PendingCompletions(t.Context(), swapA); err != nil || len(left) != 0 {
		t.Fatalf("tier A's pending completions are %+v, %v once settled and acknowledged; want none", left, err)
	}
}

// AND THE HANDED COMPLETION OUTLIVES A RESTART BETWEEN ITS HAND-OVER AND ITS ADOPTION: tier A's
// listener restores it, as it restores its own.
func TestAHandedCompletionIsRestoredByItsTiersNextListener(t *testing.T) {
	t.Parallel()

	st := stageSwap(t, setX, "")
	st.bind(t)

	if err := st.b.handle(t.Context(), st.completion()); err != nil {
		t.Fatalf("tier B's hand-over: %v", err)
	}

	restarted := NewListener(st.a, swapA, &fakeSession{}, WithRunner(st.nodes), WithCompletionStore(st.db),
		WithScaleSetID(setY))
	if err := restarted.restoreCompletions(t.Context()); err != nil {
		t.Fatalf("restore: %v", err)
	}

	restarted.retryCleanup(t.Context())

	if !released(t, st.a, st.runner.LeaseID) {
		t.Fatal("tier A's lease is still open; want it released by tier A's restarted listener")
	}
}

// WHAT THE PLANE'S RECORD DOES NOT PROVE IS STILL A RESPONSE BILLET CANNOT ACT ON (#2376): a runner of
// another tier whose set is not recorded (a lease minted before migration 179), is recorded as
// another set (a JIT registration belongs to one set for life, so the session contradicts the
// plane's proof), or is under another owner.
func TestAnotherTiersRunnerTheRecordDoesNotPutOnThisSetStillStopsTheListener(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		set   int64
		owner string
	}{
		"its set not recorded":         {set: 0},
		"recorded as another set":      {set: setY},
		"recorded under another owner": {set: setX, owner: "someone-else"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := stageSwap(t, tc.set, tc.owner)

			err := st.b.handle(t.Context(), &Message{MessageID: 1, Statistics: &Statistics{TotalAssignedJobs: 1},
				Started: []dispatch.Job{{RunnerID: 4242, RunnerName: st.runner.RunnerName, JobID: "J-x", RunID: 9}}})
			if !errors.Is(err, ErrUntrustworthySession) || !sessionFatal(err) {
				t.Fatalf("the start: %v, want the session refused", err)
			}

			st.bind(t)

			if err := st.b.handle(t.Context(), st.completion()); !errors.Is(err, ErrUntrustworthySession) {
				t.Fatalf("the completion: %v, want the session refused", err)
			}

			if handed, err := st.db.PendingCompletions(t.Context(), swapA); err != nil || len(handed) != 0 {
				t.Fatalf("tier A's pending completions are %+v, %v; want nothing handed over", handed, err)
			}
		})
	}
}

// A TIER RETIRES ITS IDLE RUNNERS OF THE SET IT LEFT (#2376): they would take that set's work for a
// shape the config now gives another tier, so its listener on its new set claims them as it claims a
// surplus member.
func TestATierRetiresItsIdleRunnerOfTheSetItLeft(t *testing.T) {
	t.Parallel()

	st := stageSwap(t, setX, "")

	if err := st.after.reconcilePool(t.Context(), 0); err != nil {
		t.Fatalf("tier A's reconcile on set Y: %v", err)
	}

	// RETIRED, OR BEING: with no registry to ask, its retirement completes and the member is forgotten.
	member, err := st.a.PoolRunnerByName(t.Context(), st.runner.RunnerName)
	if errors.Is(err, alloc.ErrLeaseNotFound) {
		return
	}

	if err != nil || member.Status == alloc.PoolRunnerIdle || member.Status == alloc.PoolRunnerBusy {
		t.Fatalf("tier A's idle runner of set X is %+v, %v; want it retired or being retired", member, err)
	}
}

// AND A BUSY ONE FINISHES ITS JOB, WHILE ITS TIER BUYS FOR ITS NEW SET (#2376): a runner of the set the
// tier left serves none of the new set's work, so it does not hold back a purchase for it (#1199's
// shape), and it is not retired under its job.
func TestASwappedTierBuysForItsNewSetBesideItsBusyRunnerOfTheOld(t *testing.T) {
	t.Parallel()

	st := stageSwap(t, setX, "")
	st.bind(t)

	if err := st.after.reconcilePool(t.Context(), 1); err != nil {
		t.Fatalf("tier A's reconcile on set Y: %v", err)
	}

	runners, err := st.a.PoolRunners(t.Context(), swapA)
	if err != nil || len(runners) != 2 {
		t.Fatalf("tier A's pool is %+v, %v; want its busy runner of set X and one bought for set Y", runners, err)
	}

	member, err := st.a.PoolRunnerByName(t.Context(), st.runner.RunnerName)
	if err != nil || member.Status != alloc.PoolRunnerBusy {
		t.Fatalf("tier A's busy runner of set X is %+v, %v; want it left to finish its job", member, err)
	}
}
