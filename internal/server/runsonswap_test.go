package server

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
	// during runs inside each destroy, before it is recorded.
	during func()
}

func (n *swapNodes) Destroy(_ context.Context, requestID int64) error {
	if n.during != nil {
		n.during()
	}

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
	srv    *Server
}

// stageSwap stages the swap with the runner's lease recording set X under no owner.
func stageSwap(t *testing.T) *swapStage {
	t.Helper()

	return stageSwapAs(t, setX, "", "", setX)
}

// stageSwapAs stages it with the runner's lease recording set (0 records none) under owner, and tier
// B's listener under bOwner on bSet (0 names none).
func stageSwapAs(t *testing.T, set int64, owner, bOwner string, bSet int) *swapStage {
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

	// AS THE CONTROL PLANE BUILDS THEM (runTier): launches and completions' destroys beside the loop.
	st := &swapStage{a: a, db: db, runner: runners[0], nodes: nodes, srv: srv,
		b: NewListener(a, swapB, &fakeSession{},
			append(srv.listenerOpts(nil), WithScaleSetID(bSet), WithGitHubTarget(bOwner), WithBackgroundLaunches())...),
		after: NewListener(a, swapA, &fakeSession{},
			append(srv.listenerOpts(nil), WithScaleSetID(setY), WithBackgroundLaunches())...)}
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

	st := stageSwap(t)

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
	if bought, err := st.a.ActiveRunnerLeases(t.Context(), swapB); err != nil || bought != 0 {
		t.Fatalf("tier B holds %d runner leases, %v; want none bought for the job tier A's runner runs", bought, err)
	}

	st.b.mu.Lock()
	waiting, known := st.b.waitingFor, st.b.demandKnown
	st.b.mu.Unlock()

	if !known || waiting != 1 {
		t.Fatalf("tier B publishes %d waiting (known %t); want the job counted as its own demand still", waiting, known)
	}

	// NOR DOES IT HOLD THE FLEET'S LINE as a tier waiting for room, which the job it counts is not.
	if _, _, waits := st.b.order.waitingSince(swapB); waits {
		t.Fatal("the order records tier B waiting for a job another tier's runner runs")
	}
}

// AN OWNER IS ONE OWNER HOWEVER IT IS SPELLED: a listener naming acme takes tier A's runner whose
// lease records ACME, as GitHub's owner names are case-insensitive.
func TestAStartOfTheSwappedTiersRunnerUnderItsOwnerSpelledOtherwise(t *testing.T) {
	t.Parallel()

	st := stageSwapAs(t, setX, "ACME", "acme", setX)

	if err := st.b.handle(t.Context(), &Message{MessageID: 1, Statistics: &Statistics{TotalAssignedJobs: 1},
		Started: []dispatch.Job{{RunnerID: 4242, RunnerName: st.runner.RunnerName, JobID: "J-x", RunID: 9}}}); err != nil {
		t.Fatalf("tier B's listener answered the start of tier A's runner under its owner with %v", err)
	}

	if member, err := st.a.PoolRunnerByName(t.Context(), st.runner.RunnerName); err != nil ||
		member.Status != alloc.PoolRunnerBusy || member.JobID != "J-x" {
		t.Fatalf("tier A's runner is %+v, %v; want it busy with J-x", member, err)
	}
}

// AND ITS COMPLETION IS TIER A'S TO SETTLE (#2376): tier B records it under tier A and the runner's
// own launch request, with the lease it releases, and tier A's listener adopts it and destroys and
// releases the lease as its own, the one renewer of it. Once GitHub has tier B's acknowledgement and
// tier A has settled it, nothing of it is left.
func TestACompletionOfTheSwappedTiersRunnerIsSettledByItsOwnTier(t *testing.T) {
	t.Parallel()

	st := stageSwap(t)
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

	if result, err := st.a.RecordedJobResult(t.Context(), st.runner.LeaseID); err != nil || result != "Succeeded" {
		t.Fatalf("tier A's lease records %q, %v; want GitHub's result from the completion tier B heard", result, err)
	}

	// RETIRED BY ITS TIER AS IT DESTROYS IT, under the entry that names it.
	var (
		during    alloc.PoolRunner
		duringErr error
	)

	st.nodes.during = func() {
		during, duringErr = st.a.PoolRunnerByName(context.WithoutCancel(t.Context()), st.runner.RunnerName)
	}

	// NOTHING SETTLED BEFORE TIER A HAS IT: its lease open, nothing destroyed.
	if released(t, st.a, st.runner.LeaseID) || len(st.nodes.destroys()) != 0 {
		t.Fatalf("tier A's lease was settled before its tier adopted the completion: destroyed %v", st.nodes.destroys())
	}

	st.after.retryCleanup(t.Context())
	st.after.attempts.Wait()

	if !released(t, st.a, st.runner.LeaseID) {
		t.Fatal("tier A's lease is still open; want it released by tier A's listener")
	}

	if destroyed := st.nodes.destroys(); len(destroyed) != 1 || destroyed[0] != st.runner.LaunchRequestID {
		t.Fatalf("destroyed %v; want tier A's one, by its runner's launch request %d", destroyed,
			st.runner.LaunchRequestID)
	}

	if duringErr != nil || during.Status != alloc.PoolRunnerRetiring {
		t.Fatalf("tier A's runner was %+v, %v while its tier destroyed it; want it retiring", during, duringErr)
	}

	if left, err := st.db.PendingCompletions(t.Context(), swapA); err != nil || len(left) != 0 {
		t.Fatalf("tier A's pending completions are %+v, %v once settled and acknowledged; want none", left, err)
	}

	// AND ITS POOL ROW, retired by its tier and acknowledged under it by tier B.
	if member, err := st.a.PoolRunnerByName(t.Context(), st.runner.RunnerName); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("tier A's runner is %+v, %v once settled and acknowledged; want it forgotten", member, err)
	}
}

// AND THE HANDED COMPLETION OUTLIVES A RESTART BETWEEN ITS HAND-OVER AND ITS ADOPTION: tier A's
// listener restores it, as it restores its own.
func TestAHandedCompletionIsRestoredByItsTiersNextListener(t *testing.T) {
	t.Parallel()

	st := stageSwap(t)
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
		set          int64
		owner, under string
		bSet         int
	}{
		"its set not recorded":                         {set: 0, bSet: setX},
		"recorded as another set":                      {set: setY, bSet: setX},
		"recorded under another owner":                 {set: setX, owner: "someone-else", bSet: setX},
		"its owner not recorded, the listener's named": {set: setX, under: "acme", bSet: setX},
		"a listener naming no set":                     {set: 0, bSet: 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := stageSwapAs(t, tc.set, tc.owner, tc.under, tc.bSet)

			err := st.b.handle(t.Context(), &Message{MessageID: 1, Statistics: &Statistics{TotalAssignedJobs: 1},
				Started: []dispatch.Job{{RunnerID: 4242, RunnerName: st.runner.RunnerName, JobID: "J-x", RunID: 9}}})
			if !errors.Is(err, ErrUntrustworthySession) || !sessionFatal(err) || !strings.Contains(err.Error(), "belongs to tier") {
				t.Fatalf("the start: %v, want the session refused for a runner of another tier", err)
			}

			st.bind(t)

			if err := st.b.handle(t.Context(), st.completion()); !errors.Is(err, ErrUntrustworthySession) ||
				!strings.Contains(err.Error(), "belongs to tier") {
				t.Fatalf("the completion: %v, want the session refused for a runner of another tier", err)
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

	st := stageSwap(t)

	// ONE WANTED ON SET Y: counted as serving it, the old runner would be no surplus, and nothing
	// would be bought.
	if err := st.after.reconcilePool(t.Context(), 1); err != nil {
		t.Fatalf("tier A's reconcile on set Y: %v", err)
	}

	st.after.waitForLaunches(t)

	runners, err := st.a.PoolRunners(t.Context(), swapA)
	if err != nil || !slices.ContainsFunc(runners, func(r alloc.PoolRunner) bool { return r.LeaseID != st.runner.LeaseID }) {
		t.Fatalf("tier A's pool is %+v, %v; want a runner bought for set Y", runners, err)
	}

	// RETIRED: with no registry to ask, its retirement completes and the member is forgotten.
	if member, err := st.a.PoolRunnerByName(t.Context(), st.runner.RunnerName); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("tier A's idle runner of set X is %+v, %v; want it retired and forgotten", member, err)
	}

	// AND ONLY IT: the runner bought for set Y records no set yet, and stays.
	for _, r := range runners {
		if r.LeaseID == st.runner.LeaseID {
			continue
		}

		if member, err := st.a.PoolRunnerByName(t.Context(), r.RunnerName); err != nil ||
			member.Status != alloc.PoolRunnerIdle {
			t.Fatalf("the runner bought for set Y is %+v, %v; want it idle, not retired", member, err)
		}
	}
}

// A TIER MOVED TO ANOTHER TARGET RETIRES ITS IDLE RUNNER OF THE OLD ONE (#2666), whose set may have the
// new set's own number, or none recorded: counted as serving, it left the new target's job waiting.
// One the ledger puts on this target, however it is spelled, or on none, stays.
func TestATierRetiresItsIdleRunnerOfTheTargetItLeft(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		set   int64
		owner string
		left  bool
	}{
		"the same number on the old target": {set: setY, owner: "old-org", left: true},
		"no set recorded on the old target": {owner: "old-org", left: true},
		"this target spelled otherwise":     {set: setY, owner: "New-Org"},
		"no target recorded":                {set: setY},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := stageSwapAs(t, tc.set, tc.owner, "", setX)
			WithGitHubTarget("new-org")(st.after)

			// AS THE NODE PLANE RECORDS IT, on the pool's row beside the lease.
			if err := st.a.RegisterPoolRunner(t.Context(), alloc.PoolRunner{LeaseID: st.runner.LeaseID, Tier: swapA,
				LaunchRequestID: st.runner.LaunchRequestID, RunnerName: st.runner.RunnerName,
				GitHubTarget: tc.owner}); err != nil {
				t.Fatal(err)
			}

			here, there := &targetRegistry{}, &targetRegistry{}
			WithRunnerRegistry(here)(st.after)
			withRegistries(func(path string) RunnerRegistry {
				if path == tc.owner {
					return there
				}

				return nil
			})(st.after)

			if err := st.after.reconcilePool(t.Context(), 1); err != nil {
				t.Fatalf("the moved tier's reconcile: %v", err)
			}

			st.after.waitForLaunches(t)

			runners, err := st.a.PoolRunners(t.Context(), swapA)
			if err != nil {
				t.Fatal(err)
			}

			bought := slices.ContainsFunc(runners, func(r alloc.PoolRunner) bool { return r.LeaseID != st.runner.LeaseID })
			member, err := st.a.PoolRunnerByName(t.Context(), st.runner.RunnerName)

			if retired := errors.Is(err, alloc.ErrLeaseNotFound); bought != tc.left || retired != tc.left {
				t.Errorf("bought %t and retired %t (%v), want both %t", bought, retired, err, tc.left)
			}

			if !tc.left && (err != nil || member.Status != alloc.PoolRunnerIdle) {
				t.Errorf("the runner that serves the tier is %+v, %v; want it idle", member, err)
			}

			// WITHDRAWN WHERE IT IS REGISTERED, never from the target the tier serves now.
			if (there.asked > 0) != tc.left || here.asked != 0 {
				t.Errorf("asked its old target %d times and the new %d", there.asked, here.asked)
			}
		})
	}
}

// record puts a runner's lease on set under owner, as the node plane does once it is minted.
func (st *swapStage) record(t *testing.T, leaseID string, set int64, owner string) {
	t.Helper()

	lease, err := st.a.Lease(t.Context(), leaseID)
	if err != nil {
		t.Fatal(err)
	}

	if err := st.a.RecordLeaseGitHubTarget(t.Context(), lease.ID, lease.Epoch, owner); err != nil {
		t.Fatal(err)
	}

	if err := st.a.RecordLeaseScaleSet(t.Context(), lease.ID, lease.Epoch, set); err != nil {
		t.Fatal(err)
	}
}

// AND ONLY THAT ONE: an idle runner recorded on the target the tier serves now is looked at in the
// same pass, and stays.
func TestAMovedTierRetiresNoneOfItsNewTargetsIdleRunners(t *testing.T) {
	t.Parallel()

	st := stageSwapAs(t, setY, "old-org", "", setX)

	// BOUGHT BEFORE THE LISTENER NAMES ITS TARGET, so both are there when the pass begins.
	if err := st.after.reconcilePool(t.Context(), 2); err != nil {
		t.Fatal(err)
	}

	st.after.waitForLaunches(t)

	runners, err := st.a.PoolRunners(t.Context(), swapA)
	if err != nil || len(runners) != 2 {
		t.Fatalf("tier A's pool is %+v, %v; want two idle runners", runners, err)
	}

	serving := runners[0]
	if serving.LeaseID == st.runner.LeaseID {
		serving = runners[1]
	}

	st.record(t, serving.LeaseID, setY, "New-Org")
	WithGitHubTarget("new-org")(st.after)

	here, there := &targetRegistry{}, &targetRegistry{}
	WithRunnerRegistry(here)(st.after)
	withRegistries(func(path string) RunnerRegistry {
		if path == "old-org" {
			return there
		}

		return nil
	})(st.after)

	if err := st.after.reconcilePool(t.Context(), 1); err != nil {
		t.Fatal(err)
	}

	st.after.waitForLaunches(t)

	if member, err := st.a.PoolRunnerByName(t.Context(), st.runner.RunnerName); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Errorf("the old target's idle runner is %+v, %v; want it retired and forgotten", member, err)
	}

	if member, err := st.a.PoolRunnerByName(t.Context(), serving.RunnerName); err != nil ||
		member.Status != alloc.PoolRunnerIdle {
		t.Errorf("this target's idle runner is %+v, %v; want it idle", member, err)
	}

	if here.asked != 0 || there.asked != 1 {
		t.Errorf("asked this target %d times and the old one %d, want 0 and 1", here.asked, there.asked)
	}
}

// EVERY COUNT THE LISTENER MAKES OF WHAT SERVES IT leaves the old target's busy runner out: the one
// after a launch, the one a retirement asks for, and the one an assignment is bought against. A drain
// reads the first two, and would take a waiting job for one that runs.
func TestAMovedTiersDemandCountsNoneOfItsOldTargetsRunners(t *testing.T) {
	t.Parallel()

	const desired = 6

	st := stageSwapAs(t, setY, "old-org", "", setX)
	WithGitHubTarget("new-org")(st.after)
	st.bind(t)

	waiting := func() int {
		st.after.mu.Lock()
		defer st.after.mu.Unlock()

		if !st.after.demandKnown {
			t.Error("the tier's demand is unknown")
		}

		return st.after.waitingFor
	}

	if err := st.after.reconcilePool(t.Context(), desired); err != nil {
		t.Fatal(err)
	}

	published := waiting()

	st.after.waitForLaunches(t)

	runners, err := st.a.PoolRunners(t.Context(), swapA)
	if err != nil || len(runners) < 2 || len(runners) > desired {
		t.Fatalf("tier A's pool is %+v, %v; want its busy runner, some bought, and demand left", runners, err)
	}

	bought := len(runners) - 1

	if published != desired-bought {
		t.Errorf("published %d waiting after buying %d of %d", published, bought, desired)
	}

	st.after.recountDemand(t.Context(), desired)

	if again := waiting(); again != desired-bought {
		t.Errorf("recounted %d waiting beside %d of %d", again, bought, desired)
	}

	if active, err := st.after.activePoolMembers(t.Context()); err != nil || active != bought {
		t.Errorf("an assignment is bought against %d runners, %v; want %d", active, err, bought)
	}
}

// A RUNNER THAT SERVES THE TIER IS NOT RETIRED beside one that does not: what was not recorded, on
// either side, or is only spelled another way, says nothing.
func TestARunnerLeftItsTiersSetOnlyOnWhatIsRecorded(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		target string
		reg    alloc.LeaseRegistration
		left   bool
	}{
		"nothing recorded":            {target: "acme"},
		"this set of this target":     {target: "acme", reg: alloc.LeaseRegistration{ScaleSetID: setY, Owner: "acme"}},
		"its target spelled another":  {target: "acme", reg: alloc.LeaseRegistration{ScaleSetID: setY, Owner: "Acme"}},
		"its target not recorded":     {target: "acme", reg: alloc.LeaseRegistration{ScaleSetID: setY}},
		"a tier that names no target": {reg: alloc.LeaseRegistration{ScaleSetID: setY, Owner: "acme"}},
		"another set":                 {target: "acme", reg: alloc.LeaseRegistration{ScaleSetID: setX, Owner: "acme"}, left: true},
		"this number elsewhere":       {target: "acme", reg: alloc.LeaseRegistration{ScaleSetID: setY, Owner: "old"}, left: true},
		"no set, elsewhere":           {target: "acme", reg: alloc.LeaseRegistration{Owner: "old"}, left: true},
	} {
		if got := (&Listener{scaleSetID: setY, githubTarget: tc.target}).leftSet(tc.reg); got != tc.left {
			t.Errorf("%s: left is %t, want %t", name, got, tc.left)
		}
	}
}

// AND A BUSY ONE FINISHES ITS JOB, WHILE ITS TIER BUYS FOR ITS NEW SET (#2376): a runner of the set the
// tier left serves none of the new set's work, so it does not hold back a purchase for it (#1199's
// shape), and it is not retired under its job.
func TestASwappedTierBuysForItsNewSetBesideItsBusyRunnerOfTheOld(t *testing.T) {
	t.Parallel()

	for name, stage := range map[string]func(t *testing.T) *swapStage{
		"of another set": stageSwap,
		"of this number on the target it left": func(t *testing.T) *swapStage {
			t.Helper()

			st := stageSwapAs(t, setY, "old-org", "", setX)
			WithGitHubTarget("new-org")(st.after)

			return st
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := stage(t)
			st.bind(t)

			if err := st.after.reconcilePool(t.Context(), 1); err != nil {
				t.Fatalf("tier A's reconcile on set Y: %v", err)
			}

			st.after.waitForLaunches(t)

			runners, err := st.a.PoolRunners(t.Context(), swapA)
			if err != nil || len(runners) != 2 {
				t.Fatalf("tier A's pool is %+v, %v; want its busy runner and one bought for set Y", runners, err)
			}

			member, err := st.a.PoolRunnerByName(t.Context(), st.runner.RunnerName)
			if err != nil || member.Status != alloc.PoolRunnerBusy {
				t.Fatalf("tier A's busy runner is %+v, %v; want it left to finish its job", member, err)
			}
		})
	}
}

// waitForLaunches waits for the launches this listener runs beside its loop.
func (l *Listener) waitForLaunches(t *testing.T) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	waitUntil(ctx, t, "the tier's launches to settle", func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()

		return len(l.flights) == 0
	})
}

// TIER A'S RECONCILE BETWEEN THE HAND-OVER AND ITS ADOPTION RETIRES NOTHING (#2376 review, P1): the
// runner's pool row is its tier's to retire, once its cleanup entry holds the completion, so the
// reconcile's retry of retiring members cannot retire it a second time by another way, and the one
// destroy is the completion's.
func TestAReconcileBetweenAHandOverAndItsAdoptionRetiresNothing(t *testing.T) {
	t.Parallel()

	st := stageSwap(t)
	st.bind(t)

	if err := st.b.handle(t.Context(), st.completion()); err != nil {
		t.Fatalf("tier B's hand-over: %v", err)
	}

	if err := st.after.reconcilePool(t.Context(), 0); err != nil {
		t.Fatalf("tier A's reconcile before its adoption: %v", err)
	}

	if member, err := st.a.PoolRunnerByName(t.Context(), st.runner.RunnerName); err != nil ||
		member.Status != alloc.PoolRunnerBusy {
		t.Fatalf("tier A's runner is %+v, %v before its tier adopted its completion; want it still busy", member, err)
	}

	if destroyed := st.nodes.destroys(); len(destroyed) != 0 {
		t.Fatalf("destroyed %v before tier A adopted the completion; want nothing", destroyed)
	}

	st.after.retryCleanup(t.Context())
	st.after.attempts.Wait()

	if destroyed := st.nodes.destroys(); len(destroyed) != 1 || destroyed[0] != st.runner.LaunchRequestID {
		t.Fatalf("destroyed %v; want the completion's one, by the runner's launch request %d", destroyed,
			st.runner.LaunchRequestID)
	}

	if !released(t, st.a, st.runner.LeaseID) {
		t.Fatal("tier A's lease is still open after its adoption")
	}

	if left, err := st.db.PendingCompletions(t.Context(), swapA); err != nil || len(left) != 0 {
		t.Fatalf("tier A's pending completions are %+v, %v; want none once settled and acknowledged", left, err)
	}
}

// AND A RUNNING LISTENER TAKES THE HAND-OVER UP BY ITSELF (#2376): tier A's listener, running as the
// control plane runs it, joins the handoffs before it restores, and the notice wakes its cleanup loop,
// which settles the completion with no one calling it.
func TestARunningTierSettlesWhatAnotherTierHandsOver(t *testing.T) {
	t.Parallel()

	st := stageSwap(t)
	st.bind(t)

	// HANDED OVER ONLY ONCE RUN IS POLLING, past its restore, so only the notice's adoption can take it.
	polling := make(chan struct{})

	var once sync.Once

	running := NewListener(st.a, swapA, &fakeSession{longPoll: 20 * time.Millisecond,
		onPoll: func(int) { once.Do(func() { close(polling) }) }},
		append(st.srv.listenerOpts(nil), WithScaleSetID(setY), WithBackgroundLaunches())...)

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- running.Run(ctx) }()

	t.Cleanup(func() {
		stop()
		<-done
	})

	// WITHIN LESS THAN THE CLEANUP LOOP'S TICK (a third of the lease TTL), so only the notice's wake
	// can be what settles it.
	within, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	waitUntil(within, t, "tier A's listener to join the handoffs", func() bool {
		st.srv.handoffs.mu.Lock()
		defer st.srv.handoffs.mu.Unlock()

		return st.srv.handoffs.byTier[swapA] == running
	})

	select {
	case <-polling:
	case <-within.Done():
		t.Fatal("tier A's running listener never polled")
	}

	if err := st.b.handle(t.Context(), st.completion()); err != nil {
		t.Fatalf("tier B's hand-over: %v", err)
	}

	waitUntil(within, t, "tier A's running listener to release its lease", func() bool {
		return released(t, st.a, st.runner.LeaseID)
	})
}

// A SWAP BOTH WAYS AT ONCE SETTLES BOTH (#2376): each tier holds a runner of the other's set, each
// listener hands the other's completion over, and each settles its own.
func TestASymmetricSwapSettlesEachTiersRunnerUnderItsOwnTier(t *testing.T) {
	t.Parallel()

	st := stageSwap(t)
	st.bind(t)

	// TIER B'S RUNNER, LAUNCHED ON SET Y BEFORE THE SWAP and bound to its job.
	beforeB := NewListener(st.a, swapB, &fakeSession{}, append(st.srv.listenerOpts(nil), WithScaleSetID(setY))...)
	if err := beforeB.reconcilePool(t.Context(), 1); err != nil {
		t.Fatalf("tier B's reconcile on set Y: %v", err)
	}

	runnersB, err := st.a.PoolRunners(t.Context(), swapB)
	if err != nil || len(runnersB) != 1 {
		t.Fatalf("tier B's pool is %+v, %v; want its one runner", runnersB, err)
	}

	leaseB, err := st.a.Lease(t.Context(), runnersB[0].LeaseID)
	if err != nil {
		t.Fatalf("read tier B's lease: %v", err)
	}

	if err := st.a.RecordLeaseScaleSet(t.Context(), leaseB.ID, leaseB.Epoch, setY); err != nil {
		t.Fatalf("record the set tier B's runner was minted on: %v", err)
	}

	if _, err := st.a.StartPoolRunner(t.Context(), leaseB.ID, swapB, 5151, runnersB[0].RunnerName, 33, 10, "J-y",
		alloc.JobIdentity{}); err != nil {
		t.Fatalf("bind tier B's runner: %v", err)
	}

	st.srv.handoffs.join(st.b)

	// EACH SESSION DELIVERS THE OTHER TIER'S COMPLETION.
	if err := st.b.handle(t.Context(), st.completion()); err != nil {
		t.Fatalf("tier B's listener handing tier A's completion over: %v", err)
	}

	if err := st.after.handle(t.Context(), &Message{MessageID: 8, Statistics: &Statistics{TotalAssignedJobs: 0},
		Completed: []dispatch.Job{{RunnerID: 5151, RunnerName: runnersB[0].RunnerName, JobID: "J-y", RunID: 10,
			RequestID: 33, Result: "Failed"}}}); err != nil {
		t.Fatalf("tier A's listener handing tier B's completion over: %v", err)
	}

	for _, l := range []*Listener{st.after, st.b} {
		l.retryCleanup(t.Context())
		l.attempts.Wait()
	}

	for _, lease := range []string{st.runner.LeaseID, leaseB.ID} {
		if !released(t, st.a, lease) {
			t.Fatalf("lease %s is still open; want each tier's runner settled by its own tier", lease)
		}
	}

	destroyed := st.nodes.destroys()
	slices.Sort(destroyed)

	want := []int64{st.runner.LaunchRequestID, runnersB[0].LaunchRequestID}
	slices.Sort(want)

	if !slices.Equal(destroyed, want) {
		t.Fatalf("destroyed %v; want each runner once, by its own tier's launch request %v", destroyed, want)
	}

	for _, tier := range []string{swapA, swapB} {
		if left, err := st.db.PendingCompletions(t.Context(), tier); err != nil || len(left) != 0 {
			t.Fatalf("tier %s's pending completions are %+v, %v; want none once settled and acknowledged",
				tier, left, err)
		}
	}
}

// A REDELIVERY AFTER ITS TIER SETTLED THE HAND-OVER OWES ONLY ITS ACKNOWLEDGEMENT (#2376 review round two,
// P1). Tier B's acknowledgement is refused, so GitHub redelivers its message after tier A has destroyed and
// released the runner's lease: the closed lease is answered as restorePoolLease answers one of a tier's
// own, and the redelivery is acknowledged under tier A, which forgets the rows. A stale notice of a
// settled row adopts nothing.
func TestARedeliveredHandOverAfterItsTierSettledItIsAcknowledged(t *testing.T) {
	t.Parallel()

	st := stageSwap(t)
	st.bind(t)

	var refuse sync.Mutex

	refusing := true

	session, ok := st.b.session.(*fakeSession)
	if !ok {
		t.Fatalf("tier B's session is a %T", st.b.session)
	}

	session.onDelete = func(int64) error {
		refuse.Lock()
		defer refuse.Unlock()

		if refusing {
			return errors.New("acknowledgement refused")
		}

		return nil
	}

	if err := st.b.handle(t.Context(), st.completion()); err == nil || sessionFatal(err) {
		t.Fatalf("tier B's hand-over with its acknowledgement refused: %v, want an unacknowledged message", err)
	}

	st.after.retryCleanup(t.Context())
	st.after.attempts.Wait()

	if !released(t, st.a, st.runner.LeaseID) {
		t.Fatal("tier A's lease is still open; want it settled before the redelivery")
	}

	// A STALE NOTICE OF THE SETTLED ROW: nothing is adopted again.
	st.after.handedOver(st.runner.LaunchRequestID)
	st.after.retryCleanup(t.Context())
	st.after.attempts.Wait()

	if destroyed := st.nodes.destroys(); len(destroyed) != 1 {
		t.Fatalf("destroyed %v; want the one settle, nothing adopted again", destroyed)
	}

	refuse.Lock()
	refusing = false
	refuse.Unlock()

	if err := st.b.handle(t.Context(), st.completion()); err != nil {
		t.Fatalf("the redelivery after tier A settled the hand-over: %v, want it acknowledged", err)
	}

	if left, err := st.db.PendingCompletions(t.Context(), swapA); err != nil || len(left) != 0 {
		t.Fatalf("tier A's pending completions are %+v, %v; want none once the redelivery is acknowledged", left, err)
	}

	if member, err := st.a.PoolRunnerByName(t.Context(), st.runner.RunnerName); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("tier A's runner is %+v, %v; want it forgotten once acknowledged", member, err)
	}
}

// settled stages a swap whose runner's completion tier B heard and tier A settled, its row gone, and
// tells tier B again of the runner under a new message.
func (st *swapStage) settled(t *testing.T) *Message {
	t.Helper()

	st.bind(t)

	if err := st.b.handle(t.Context(), st.completion()); err != nil {
		t.Fatalf("tier B's hand-over: %v", err)
	}

	st.after.retryCleanup(t.Context())
	st.after.attempts.Wait()

	if _, err := st.a.PoolRunnerByName(t.Context(), st.runner.RunnerName); !errors.Is(err, alloc.ErrLeaseNotFound) ||
		!released(t, st.a, st.runner.LeaseID) {
		t.Fatalf("tier A's runner's row is read as %v; want it gone and its lease over", err)
	}

	again := st.completion()
	again.MessageID = 8

	return again
}

// A COMPLETION TOLD AGAIN AFTER A RUNS_ON SWAP IS ONLY ACKNOWLEDGED (#2753): its runner's row is gone and its
// lease over, recorded on this tier's own set. It was refused, which stopped the control plane at every
// start. Nothing is recorded or destroyed for it, and a start told again with it stops nothing either.
func TestACompletionToldAgainAfterASwapIsOnlyAcknowledged(t *testing.T) {
	t.Parallel()

	st := stageSwap(t)
	again := st.settled(t)
	again.Started = []dispatch.Job{{RunnerID: 4242, RunnerName: st.runner.RunnerName, JobID: "J-x", RunID: 9}}

	var acked []int64

	session, ok := st.b.session.(*fakeSession)
	if !ok {
		t.Fatalf("tier B's session is a %T", st.b.session)
	}

	session.onDelete = func(id int64) error {
		acked = append(acked, id)

		return nil
	}

	if err := st.b.handle(t.Context(), again); err != nil || !slices.Equal(acked, []int64{8}) {
		t.Fatalf("told again, tier B answered %v and acknowledged %v; want message 8 acknowledged", err, acked)
	}

	for _, l := range []*Listener{st.b, st.after} {
		l.retryCleanup(t.Context())
		l.attempts.Wait()

		if rows, err := st.db.PendingCompletions(t.Context(), l.tier); err != nil || len(rows) != 0 {
			t.Errorf("%s's pending completions are %+v, %v; want none", l.tier, rows, err)
		}
	}

	if destroyed := st.nodes.destroys(); len(destroyed) != 1 {
		t.Errorf("destroyed %v; want tier A's one settle and nothing since", destroyed)
	}
}

// AND ONLY THAT IS TAKEN: a runner recorded on another set or none, or under another owner, and one whose
// lease is still open with no row, are refused as before, for a completion and a start alike.
func TestARunnerToldAgainAfterASwapIsRefusedWithoutTheProof(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		set   int
		owner string
		open  bool
	}{
		"another set":          {set: setY},
		"no set of this one's": {},
		"another owner":        {set: setX, owner: "widgets"},
		"a lease still open":   {set: setX, open: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := stageSwap(t)
			again := st.completion()

			if tc.open {
				if err := st.a.ForgetPoolRunner(t.Context(), st.runner.LeaseID); err != nil {
					t.Fatal(err)
				}
			} else {
				again = st.settled(t)
			}

			l := NewListener(st.a, swapB, &fakeSession{}, append(st.srv.listenerOpts(nil), WithScaleSetID(tc.set),
				WithGitHubTarget(tc.owner), WithBackgroundLaunches())...)

			if err := l.handle(t.Context(), again); !errors.Is(err, ErrUntrustworthySession) {
				t.Errorf("its completion was answered %v; want it refused", err)
			}

			start := &Message{MessageID: 9, Started: []dispatch.Job{{RunnerID: 4242, RunnerName: st.runner.RunnerName,
				JobID: "J-x", RunID: 9}}}
			if err := l.handle(t.Context(), start); !errors.Is(err, ErrUntrustworthySession) {
				t.Errorf("its start was answered %v; want it refused", err)
			}
		})
	}
}
