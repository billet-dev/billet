package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
)

// custodyFixture is a tier with one finished job whose node answers that it is holding the compute.
type custodyFixture struct {
	db    *state.DB
	a     *alloc.Allocator
	tier  string
	job   dispatch.Job
	lease *alloc.Lease
	l     *Listener

	// now is the allocator's clock.
	now time.Time
	// asked is each destroy the node was sent, and answer what it says to one.
	asked  []sentDestroy
	answer error
	// during, when set, runs inside each destroy.
	during func()
	// unbound counts the destroys sent with no lease, and unboundAnswer is what they get.
	unbound       int
	unboundAnswer error
}

// sentDestroy is what a completion's bound destroy names, all of which the plane reads.
type sentDestroy struct {
	request     int64
	result      string
	lease, node string
	epoch       int64
	outcome     alloc.Phase
}

func (f *custodyFixture) Launch(context.Context, *alloc.Lease, dispatch.Job) error { return nil }

func (f *custodyFixture) Destroy(context.Context, int64) error {
	f.unbound++

	return f.unboundAnswer
}

func (f *custodyFixture) DestroyCompletedBound(_ context.Context, request int64, result, leaseID, node string,
	epoch int64, outcome alloc.Phase, _ dispatch.CacheAuthority,
) error {
	f.asked = append(f.asked, sentDestroy{request, result, leaseID, node, epoch, outcome})
	if f.during != nil {
		f.during()
	}

	return f.answer
}

func newCustodyFixture(t *testing.T) *custodyFixture {
	t.Helper()

	tiers := []config.Tier{tier("billet-4vcpu-custody")}
	f := &custodyFixture{db: openState(t), tier: tiers[0].Label, now: time.Now().UTC(),
		job:           dispatch.Job{RequestID: 7, RunID: 70, Result: "succeeded", CompletionID: 3},
		answer:        fmt.Errorf("%w: held until its compute is confirmed gone", dispatch.ErrCustody),
		unboundAnswer: errors.New("a completion's destroy was sent without its lease")}

	a, err := alloc.New(f.db, alloc.Limits{MaxVCPU: 8, MaxMemory: 64 * config.GiB}, tiers,
		alloc.WithClock(func() time.Time { return f.now }))
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}
	registerDefaultHosts(t, a)
	f.a = a
	f.l = f.listener()
	f.lease = holdRunning(t, f.l, a, f.tier, f.job.RequestID)
	f.job.RunnerName = provider.InstanceName(f.lease.ID)
	if err := a.Bind(t.Context(), f.lease.ID, f.lease.Epoch, f.lease.TargetNode); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	f.lease.Node = f.lease.TargetNode
	f.setPhase(t, alloc.PhaseCustody)

	if _, err := f.l.recordCompletion(t.Context(), f.job); err != nil {
		t.Fatalf("recordCompletion: %v", err)
	}

	return f
}

// listener is one control plane's listener over the fixture's ledger, its retries unpaced.
func (f *custodyFixture) listener() *Listener {
	return NewListener(f.a, f.tier, &fakeSession{}, WithCompletionStore(f.db), WithRunner(f),
		WithCleanupRetryPacing(0, 0))
}

func (f *custodyFixture) setPhase(t *testing.T, phase alloc.Phase) {
	t.Helper()

	if err := f.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE leases SET phase = $1 WHERE id = $2`,
			string(phase), f.lease.ID)

		return err
	}); err != nil {
		t.Fatalf("set the lease to %s: %v", phase, err)
	}
}

// owed is whether the ledger still holds the completion as an obligation.
func (f *custodyFixture) owed(t *testing.T) bool {
	t.Helper()

	rows, err := f.db.PendingCompletions(t.Context(), f.tier)
	if err != nil {
		t.Fatalf("PendingCompletions: %v", err)
	}
	for i := range rows {
		if rows[i].RequestID == f.job.RequestID && !rows[i].Retired {
			return true
		}
	}

	return false
}

func (f *custodyFixture) wantAsked(t *testing.T, n int, why string) {
	t.Helper()

	if len(f.asked) != n {
		t.Fatalf("the node was asked %d times, want %d: %s", len(f.asked), n, why)
	}
	want := sentDestroy{f.job.RequestID, f.job.Result, f.lease.ID, f.lease.Node, f.lease.Epoch, alloc.PhaseDone}
	for _, got := range f.asked {
		if got != want {
			t.Fatalf("a destroy named %+v, want %+v", got, want)
		}
	}
}

func (f *custodyFixture) wantDone(t *testing.T) {
	t.Helper()

	if _, err := f.a.Lease(t.Context(), f.lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("the lease is still open: %v", err)
	}
	if outcome, err := f.a.HistoryOutcome(t.Context(), f.lease.ID); err != nil || outcome != string(alloc.PhaseDone) {
		t.Fatalf("the job was recorded %q (%v), want done", outcome, err)
	}
	if f.owed(t) {
		t.Error("the completion is still owed after its lease ended")
	}
	if len(f.l.cleanup) != 0 {
		t.Errorf("the listener still keeps %d obligation(s) after the lease ended", len(f.l.cleanup))
	}
}

// A NODE'S "I AM HOLDING THIS" DOES NOT END A COMPLETION. The process that said so can be replaced before
// its teardown is in the ledger, and the lease is then a running job's as far as the next process can read.
// The completion is kept, its lease renewed by nobody here, and the next holder is asked.
func TestACompletionHeldInCustodyIsAskedAgainUntilItsLeaseEnds(t *testing.T) {
	f := newCustodyFixture(t)

	f.l.complete(t.Context(), f.job)
	f.wantAsked(t, 1, "the completion's own destroy")

	if !f.owed(t) {
		t.Fatal("the completion was given up on one process's word")
	}
	if len(f.l.running) != 0 {
		t.Error("the listener still renews a lease its node holds, so two parties renew it")
	}

	// THE NEXT PROCESS HOLDS IT NOW and does what it is asked.
	f.answer = nil
	f.l.retryCleanup(t.Context())
	f.wantAsked(t, 2, "the ledger says custody, so the holder is asked")
	f.wantDone(t)
}

// A CONTROLLER RESTART IN BETWEEN LOSES NOTHING: the next one restores the completion with its lease.
func TestACompletionHeldInCustodySurvivesAControllerRestart(t *testing.T) {
	f := newCustodyFixture(t)
	f.l.complete(t.Context(), f.job)

	f.l = f.listener()
	if err := f.l.restoreCompletions(t.Context()); err != nil {
		t.Fatalf("restoreCompletions: %v", err)
	}

	f.answer = nil
	f.l.retryCleanup(t.Context())
	f.wantAsked(t, 2, "the restored completion asks the holder")
	f.wantDone(t)
}

// A TEARDOWN IN THE LEDGER IS WAITED FOR, NOT ASKED FOR AGAIN, and its lease's end settles the completion
// with no destroy, which names a request that could by then be another job's.
func TestACompletionWaitsForATeardownInTheLedger(t *testing.T) {
	f := newCustodyFixture(t)
	f.l.complete(t.Context(), f.job)

	f.setPhase(t, alloc.PhaseTeardown)
	f.l.retryCleanup(t.Context())
	f.wantAsked(t, 1, "a teardown on record is finished by whoever adopts the lease")
	if !f.owed(t) {
		t.Fatal("the completion was given up before its lease ended")
	}

	if err := f.a.Release(t.Context(), f.lease.ID, f.lease.Epoch, alloc.PhaseDone); err != nil {
		t.Fatalf("Release: %v", err)
	}
	f.l.retryCleanup(t.Context())
	f.wantAsked(t, 1, "an ended lease needs no destroy")
	f.wantDone(t)
}

// A LEDGER THAT CANNOT BE READ SAYS NOTHING: the completion is kept and no node is asked on it.
func TestACompletionInCustodyIsKeptWhenTheLedgerCannotBeRead(t *testing.T) {
	f := newCustodyFixture(t)
	f.l.complete(t.Context(), f.job)

	unread, cancel := context.WithCancel(t.Context())
	cancel()
	f.l.complete(unread, f.job)
	f.wantAsked(t, 1, "what the lease is could not be read")
	if !f.owed(t) || len(f.l.cleanup) != 1 {
		t.Fatal("a completion was dropped on a failed read")
	}

	// AND IT IS STILL OWED A DESTROY, which a failed read taken for an end would have settled.
	f.answer = nil
	f.l.retryCleanup(t.Context())
	f.wantAsked(t, 2, "the next read finds the lease in custody")
	f.wantDone(t)
}

// THE SAME COMPLETION DELIVERED TWICE ends one lease once, and touches no other job's.
func TestACompletionInCustodyDeliveredTwiceEndsOnlyItsOwnLease(t *testing.T) {
	f := newCustodyFixture(t)
	other := holdRunning(t, f.l, f.a, f.tier, 8)

	f.l.complete(t.Context(), f.job)
	f.l.complete(t.Context(), f.job)
	f.answer = nil
	f.l.complete(t.Context(), f.job)
	f.wantAsked(t, 3, "each delivery asks while the ledger says custody")
	f.wantDone(t)

	if _, err := f.a.Lease(t.Context(), other.ID); err != nil {
		t.Errorf("another job's lease did not survive: %v", err)
	}
	if f.l.running[8] == nil {
		t.Error("another job is no longer renewed")
	}
}

// A STOP KEEPS IT TOO: the capacity stays the holder's and the completion the next process's.
func TestAStopKeepsACompletionItsNodeHolds(t *testing.T) {
	f := newCustodyFixture(t)
	keepAll(f.l, map[int64]*pendingCleanup{f.job.RequestID: {job: f.job}})

	f.l.releaseAll(t.Context(), f.l.destroyAll(t.Context(), false, nil))
	f.wantAsked(t, 1, "a stop sends the destroy the completion owes")

	if _, err := f.a.Lease(t.Context(), f.lease.ID); err != nil {
		t.Errorf("a stop released a lease its node holds: %v", err)
	}
	if !f.owed(t) {
		t.Error("a stop gave up a completion on one process's word")
	}
}

// AN ENDING THE NODE'S INVENTORY RECORDED FIRST IS CORRECTED TO GITHUB'S, with no destroy sent: the
// result's own write is best effort, and inventory archives a job with none as failed.
func TestACompletionInCustodyCorrectsAnEndingInventoryRecorded(t *testing.T) {
	f := newCustodyFixture(t)
	f.l.complete(t.Context(), f.job)

	if err := f.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE job_history SET result = '' WHERE lease_id = $1`, f.lease.ID)

		return err
	}); err != nil {
		t.Fatalf("lose the result's write: %v", err)
	}

	epoch, err := f.a.RegisterNode(t.Context(), alloc.NodeRegistration{Name: f.lease.Node,
		Provider: f.lease.Providers[0], VCPU: 1 << 20, Memory: 1 << 20 * config.GiB})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}
	f.now = f.now.Add(2 * alloc.DefaultLeaseTTL)
	if _, err := f.a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	f.now = f.now.Add(time.Hour)
	if freed, err := f.a.ResolveQuarantineFor(t.Context(), f.lease.Node, nil, epoch,
		f.a.InventoryMark()); err != nil || freed != 1 {
		t.Fatalf("inventory reconciliation freed %d (%v), want the lease", freed, err)
	}
	if outcome, err := f.a.HistoryOutcome(t.Context(), f.lease.ID); err != nil || outcome != string(alloc.PhaseFailed) {
		t.Fatalf("inventory recorded %q (%v), want failed, or this stages nothing", outcome, err)
	}

	f.l.retryCleanup(t.Context())
	f.wantAsked(t, 1, "an ended lease needs no destroy")
	f.wantDone(t)
}

// expiry is when the ledger says the lease runs out, which only a renewal moves.
func (f *custodyFixture) expiry(t *testing.T) string {
	t.Helper()

	var at string
	if err := f.db.Reader().QueryRowContext(t.Context(), `SELECT expires_at FROM leases WHERE id = $1`,
		f.lease.ID).Scan(&at); err != nil {
		t.Fatalf("read the lease's expiry: %v", err)
	}

	return at
}

// WHO RENEWS A FINISHED JOB'S LEASE AFTER A FAILED DESTROY IS THE LEDGER'S TO SAY. In custody and teardown
// its node does, and a second renewer here would keep a dead node's lease from ever expiring. In busy a node
// renews nothing (TestANodeRenewsNoLeaseOfARunningJob), so this listener must, or the lease expires with its
// guest still running.
func TestAFailedDestroyIsRenewedHereOnlyWhereItsNodeDoesNot(t *testing.T) {
	for _, tc := range []struct {
		phase alloc.Phase
		here  bool
	}{
		{alloc.PhaseCustody, false}, {alloc.PhaseTeardown, false},
		{alloc.PhaseLaunching, true}, {alloc.PhaseOnline, true}, {alloc.PhaseBusy, true},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			f := newCustodyFixture(t)
			f.setPhase(t, tc.phase)
			f.answer = errors.New("the teardown could not be recorded")

			f.l.complete(t.Context(), f.job)
			f.wantAsked(t, 1, "the completion's own destroy")

			if here := f.l.running[f.job.RequestID] != nil; here != tc.here {
				t.Fatalf("in %s this listener renews the lease: %v, want %v", tc.phase, here, tc.here)
			}
			if !f.owed(t) || underNumber(f.l, f.job.RequestID) == nil {
				t.Fatal("a failed destroy gave the completion up")
			}

			before := f.expiry(t)
			f.now = f.now.Add(alloc.DefaultLeaseTTL / 3)
			f.l.heartbeatPass(t.Context())
			if renewed := f.expiry(t) != before; renewed != tc.here {
				t.Errorf("in %s the heartbeat renewed the lease: %v, want %v", tc.phase, renewed, tc.here)
			}

			f.answer = nil
			f.setPhase(t, alloc.PhaseBusy)
			f.l.retryCleanup(t.Context())
			f.wantDone(t)
		})
	}
}

// A NODE THAT KEEPS ANSWERING CUSTODY IS ASKED EVER LESS OFTEN, down to the ceiling; a teardown on record,
// where only the ledger is read, is read at the first pace.
func TestACompletionInCustodyIsAskedAtABoundedPace(t *testing.T) {
	f := newCustodyFixture(t)
	f.l.retryFirst, f.l.retryMax = time.Hour, 4*time.Hour

	for i, want := range []time.Duration{1, 2, 4, 4} {
		f.l.complete(t.Context(), f.job)
		if got := underNumber(f.l, f.job.RequestID).wait; got != want*time.Hour {
			t.Fatalf("after %d answers the next is in %s, want %s", i+1, got, want*time.Hour)
		}
	}

	f.l.retryCleanup(t.Context())
	f.wantAsked(t, 4, "the next attempt is not due")

	f.setPhase(t, alloc.PhaseTeardown)
	for range 3 {
		f.l.complete(t.Context(), f.job)
		if got := underNumber(f.l, f.job.RequestID).wait; got != time.Hour {
			t.Fatalf("a teardown on record is read again in %s, want %s", got, time.Hour)
		}
	}
	f.wantAsked(t, 4, "a teardown on record asks no node")
}

// NO RESULT IS NOTHING TO ASK ABOUT LATER, so custody ends that here as it always did. A lease this
// listener does not hold is the ledger's to name, and its completion is kept with it.
func TestACustodyAnswerWithNothingToAskAboutKeepsNoCompletion(t *testing.T) {
	f := newCustodyFixture(t)
	f.job.Result, f.job.CompletionID = "", 0
	f.l.runner = &fakeRunner{onDestroy: func(int64) error { return f.answer }}
	f.l.complete(t.Context(), f.job)
	if len(f.l.cleanup) != 0 || len(f.l.running) != 0 {
		t.Errorf("a job GitHub sent no completion for left cleanup %d and running %d", len(f.l.cleanup), len(f.l.running))
	}

	f = newCustodyFixture(t)
	delete(f.l.running, f.job.RequestID)
	f.l.runner = &fakeRunner{onDestroyCompleted: func(int64, string) error { return f.answer }}
	f.l.complete(t.Context(), f.job)
	if entry := underNumber(f.l, f.job.RequestID); entry == nil || !entry.inCustody || leaseIDOf(entry.lease) != f.lease.ID {
		t.Errorf("a completion whose lease only the ledger has was kept as %+v", entry)
	}
}

// A POOL MEMBER'S COMPLETION IS KEPT UNDER ITS LAUNCH, and one delivered again while its node holds the
// lease does not put the lease back among those this listener renews.
func TestARedeliveredPoolCompletionLeavesAHeldLeaseToItsNode(t *testing.T) {
	f := newCustodyFixture(t)
	member := alloc.PoolRunner{LeaseID: f.lease.ID, Tier: f.tier, LaunchRequestID: f.job.RequestID,
		RunnerID: 71, RunnerName: provider.InstanceName(f.lease.ID)}
	if err := f.a.RegisterPoolRunner(t.Context(), member); err != nil {
		t.Fatalf("RegisterPoolRunner: %v", err)
	}

	f.l.complete(t.Context(), f.job)
	if err := f.l.restorePoolLease(t.Context(), member); err != nil {
		t.Fatalf("restorePoolLease: %v", err)
	}
	if len(f.l.running) != 0 {
		t.Fatal("a redelivered completion made this listener renew a lease its node renews")
	}

	f.answer = nil
	f.l.retryCleanup(t.Context())
	f.wantAsked(t, 2, "the holder is asked under the launch's request")
	f.wantDone(t)
}

// A FORCE OF A LEASE ITS NODE HOLDS SAYS SO, and what resolves it.
func TestAForceOfAHeldFinishedJobSaysItsNodeHoldsIt(t *testing.T) {
	f := newCustodyFixture(t)
	f.l.complete(t.Context(), f.job)
	if !f.l.askedInCustody(workNumbered(f.l, f.job.RequestID)) {
		t.Fatal("the completion is not kept as held")
	}

	force := &forceFixture{a: f.a, db: f.db, l: f.l, tier: f.tier}
	recorded := force.request(t, targetFor(f.lease, f.tier, f.job.RequestID))
	f.l.forceDestroy(t.Context())

	targets, err := f.a.ForceTargets(t.Context(), recorded.Generation)
	if err != nil {
		t.Fatalf("ForceTargets: %v", err)
	}
	if len(targets) != 1 || targets[0].State != state.ForceTargetFailed || targets[0].Detail != forceHeldDetail {
		t.Errorf("the force recorded %+v, want that a node holds the lease", targets)
	}
}

// A LATER DELIVERY THAT ARRIVES WHILE THE DESTROY IS OUT does not leave the lease renewed here: the node
// answered that it holds it, whichever delivery owns the completion.
func TestACustodyAnswerOvertakenByALaterDeliveryStopsRenewal(t *testing.T) {
	f := newCustodyFixture(t)
	keepAll(f.l, map[int64]*pendingCleanup{f.job.RequestID: {job: f.job}})
	f.during = func() {
		f.l.mu.Lock()
		underNumber(f.l, f.job.RequestID).job.CompletionID++
		f.l.mu.Unlock()
	}

	f.l.complete(t.Context(), f.job)
	if !f.l.askedInCustody(workNumbered(f.l, f.job.RequestID)) || len(f.l.running) != 0 {
		t.Fatalf("held in custody %v with %d lease(s) still renewed here, want true and none",
			f.l.askedInCustody(workNumbered(f.l, f.job.RequestID)), len(f.l.running))
	}
}

// A TEARDOWN ON RECORD WHOSE NODE DID NOT SAY IT HOLDS THE LEASE IS ASKED ABOUT AGAIN: the record landed and
// the answer was lost, so the node holds nothing yet and nobody renews.
func TestATeardownRecordedWithNoAnswerIsAskedAgain(t *testing.T) {
	f := newCustodyFixture(t)
	f.setPhase(t, alloc.PhaseTeardown)
	held := f.answer
	f.answer = errors.New("the answer was lost on the way")

	f.l.complete(t.Context(), f.job)
	f.l.retryCleanup(t.Context())
	f.wantAsked(t, 2, "no node has said it holds the lease")

	f.answer = held
	f.l.retryCleanup(t.Context())
	f.wantAsked(t, 3, "still no node has said so")
	f.l.retryCleanup(t.Context())
	f.wantAsked(t, 3, "the node said it holds it, and its teardown is on record")
}

// A POOL PASS LEAVES A MEMBER ITS NODE HOLDS TO ITS COMPLETION: a second destroy names no lease, and an
// answer that nothing runs would release the capacity under the guest.
func TestAPoolPassLeavesAHeldMemberToItsCompletion(t *testing.T) {
	f := newCustodyFixture(t)
	f.l.complete(t.Context(), f.job)

	f.unboundAnswer = nil
	f.l.retirePoolMember(t.Context(), alloc.PoolRunner{LeaseID: f.lease.ID, Tier: f.tier,
		LaunchRequestID: f.job.RequestID, RunnerID: 71, RunnerName: provider.InstanceName(f.lease.ID)})
	if f.unbound != 0 {
		t.Errorf("the pool pass sent %d destroy(s) that name no lease, want none", f.unbound)
	}
	if _, err := f.a.Lease(t.Context(), f.lease.ID); err != nil {
		t.Errorf("the pool pass ended a lease its node holds: %v", err)
	}
}

// THE TEARDOWN IS TIMED ONCE, when the node takes the compute, and a redelivery does not start it again; and
// what a node said of one lease is not carried to the next under the same request.
func TestAHeldCompletionIsTimedOnceAndItsAnswerIsItsLeases(t *testing.T) {
	f := newCustodyFixture(t)
	f.l.complete(t.Context(), f.job)
	f.l.registry = &fakeRunnerRegistry{}
	if !f.l.parkCompletion(t.Context(), f.job) {
		t.Fatal("the redelivery was not parked, so this stages nothing")
	}

	entry := underNumber(f.l, f.job.RequestID)
	if entry == nil || !entry.parkedAt.IsZero() {
		t.Fatalf("a redelivery started the teardown's time again: %+v", entry)
	}

	next := *f.lease
	next.ID = "another-lease"
	f.l.parkUnreachable(f.job, &next, alloc.PhaseDone)
	if own := f.l.work(workID(next.ID)); own == nil || own.inCustody || own.nodeAnswered || !entry.nodeAnswered {
		t.Error("what a node said of one lease was kept for another")
	}
}

// THE FIRST ASK AFTER A LOST ANSWER COMES INSIDE THE LEASE'S LIFE, whatever the failures before it had
// backed off to: until the node takes the lease nobody renews it. The asks after it back off as ever.
func TestALostAnswerIsAskedAgainInsideTheLeasesLife(t *testing.T) {
	f := newCustodyFixture(t)
	f.l.retryFirst, f.l.retryMax = firstRetryEvery, maxRetryEvery
	f.setPhase(t, alloc.PhaseTeardown)
	f.answer = errors.New("the answer was lost on the way")
	keepAll(f.l, map[int64]*pendingCleanup{f.job.RequestID: {job: f.job, wait: maxRetryEvery}})

	f.l.complete(t.Context(), f.job)
	entry := underNumber(f.l, f.job.RequestID)
	if entry.wait != firstRetryEvery {
		t.Fatalf("the next ask waits %s, want %s", entry.wait, firstRetryEvery)
	}
	f.l.complete(t.Context(), f.job)
	if entry.wait != 2*firstRetryEvery {
		t.Errorf("the ask after it waits %s, want %s", entry.wait, 2*firstRetryEvery)
	}
}
