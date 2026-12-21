package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
)

// claimingLedger is the handover host's ledger answering the exit claim (#2347) as the plane does: a
// claim of the lease moves it to the claimant when moves says so, and the lease is then the claimant's,
// renewed as its own.
type claimingLedger struct {
	*recordingLedger

	mu      sync.Mutex
	moves   bool
	claimed [][]string
	// err is what a claim answers beside what it held, as the client joins a batch's failures.
	err error
	// onMove runs when a claim moves the lease, where something other than renewal said held elsewhere.
	onMove func()
}

func (l *claimingLedger) ClaimPredecessors(_ context.Context, leaseIDs []string) ([]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.claimed = append(l.claimed, slices.Clone(leaseIDs))
	if !l.moves {
		return nil, l.err
	}

	l.heldElsewhere.Store(false)

	if l.onMove != nil {
		l.onMove()
	}

	return slices.Clone(leaseIDs), l.err
}

// claims is every exit claim made so far.
func (l *claimingLedger) claims() [][]string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.claimed)
}

// exitHost is a handover host whose ledger answers the exit claim, and a process on it that adopted
// its running job and whose renewal is then answered held elsewhere.
func exitHost(t *testing.T, moves bool, opts ...Option) (*handoverHost, *claimingLedger, *Runner) {
	t.Helper()

	h := newHandoverHost(t)
	ledger := &claimingLedger{recordingLedger: h.rec, moves: moves}

	first, _ := h.process(t)
	h.launch(t, first)

	m := runningMonitor(t, h.root)
	adopter := New(ledger, h.host, &fakeJIT{setID: 7}, h.p, nil,
		append([]Option{WithMonitor(m), WithUsageCheckpoints(h.dir)}, opts...)...)

	if err := adopter.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if held := adopter.heldLeases(); !held[h.lease.ID] {
		t.Fatalf("the adopter holds %v, want the running job, or this proves nothing", held)
	}

	h.rec.heldElsewhere.Store(true)

	return h, ledger, adopter
}

// renewals counts the renewals of the host's lease sent so far.
func renewals(h *handoverHost) int {
	n := 0
	for _, e := range h.rec.sent() {
		if e == "heartbeat "+h.lease.ID {
			n++
		}
	}

	return n
}

// A HOLD WHOSE CLAIMANT ENDED IS KEPT ON THE EXIT CLAIM (#2347): the renewal is answered held elsewhere,
// the process claims the lease once with its host's earlier processes' secrets, the claim moves it, and
// the hold stays, renewed from the next pass, with nothing destroyed or released.
func TestAHoldWhoseClaimantEndedIsKeptOnTheExitClaim(t *testing.T) {
	h, ledger, adopter := exitHost(t, true)

	if err := adopter.Tend(t.Context()); err != nil {
		t.Fatalf("Tend = %v, want the hold kept on the exit claim", err)
	}

	if got := ledger.claims(); !slices.EqualFunc(got, [][]string{{h.lease.ID}}, slices.Equal) {
		t.Fatalf("the exit claims made were %v, want one of the lease", got)
	}

	if held := adopter.heldLeases(); !held[h.lease.ID] {
		t.Fatalf("after the exit claim the process holds %v, want the lease", held)
	}

	before := renewals(h)

	if err := adopter.Tend(t.Context()); err != nil {
		t.Fatalf("a second Tend: %v", err)
	}

	if renewals(h) != before+1 {
		t.Errorf("the next pass renewed the lease %d times, want once", renewals(h)-before)
	}

	if len(ledger.claims()) != 1 {
		t.Errorf("the exit claim was made %d times, want once", len(ledger.claims()))
	}

	if len(h.p.destroyAttempts) != 0 {
		t.Errorf("destroyed %v, want nothing", h.p.destroyAttempts)
	}

	for _, e := range h.rec.sent() {
		if strings.HasPrefix(e, "release ") {
			t.Errorf("released the lease: %v", h.rec.sent())
		}
	}
}

// A HOLD WHOSE CLAIMANT STILL RUNS IS LET GO WHEN THE EXIT CLAIM MOVES NOTHING (#2347): the process
// claims once, nothing moves, and it lets the hold go as before, destroying nothing.
func TestAHoldWhoseClaimantRunsIsLetGoWhenTheExitClaimMovesNothing(t *testing.T) {
	h, ledger, adopter := exitHost(t, false)

	if err := adopter.Tend(t.Context()); err != nil {
		t.Fatalf("Tend = %v, want the hold let go", err)
	}

	if len(ledger.claims()) != 1 {
		t.Errorf("the exit claim was made %d times, want once", len(ledger.claims()))
	}

	if held := adopter.heldLeases(); len(held) != 0 {
		t.Errorf("the process still holds %v", held)
	}

	if len(h.p.destroyAttempts) != 0 {
		t.Errorf("destroyed %v, want nothing", h.p.destroyAttempts)
	}
}

// A NODE RUN WITH ALLOW_UNLOCKED_DEPLOYMENT NEVER MAKES THE EXIT CLAIM (#2347): its state directory's
// lock, which proves an earlier process ended, may not be held, and a copy of the directory beside it
// could hold a live process's secret. It lets the hold go, though the claim would have moved the lease.
func TestAnUnlockedNodeNeverMakesTheExitClaim(t *testing.T) {
	h, ledger, adopter := exitHost(t, true, WithUnlockedCustody())

	if err := adopter.Tend(t.Context()); err != nil {
		t.Fatalf("Tend = %v, want the hold let go", err)
	}

	if got := ledger.claims(); len(got) != 0 {
		t.Errorf("an unlocked node made the exit claims %v, want none", got)
	}

	if held := adopter.heldLeases(); len(held) != 0 {
		t.Errorf("the unlocked node still holds %v", held)
	}

	if len(h.p.destroyAttempts) != 0 {
		t.Errorf("destroyed %v, want nothing", h.p.destroyAttempts)
	}
}

// A RECOVERY TAKES A SURVIVOR WHOSE CLAIMANT ENDED ON THE EXIT CLAIM (#2347): its take is answered held
// elsewhere, the claim moves the lease, and the take is made again and adopts it, measured as an adopted
// job is: a take refused and not made again would hold it unmeasured.
func TestARecoveryTakesASurvivorWhoseClaimantEnded(t *testing.T) {
	h := newHandoverHost(t)
	ledger := &claimingLedger{recordingLedger: h.rec, moves: true}

	first, _ := h.process(t)
	h.launch(t, first)

	h.rec.heldElsewhere.Store(true)

	m := runningMonitor(t, h.root)
	current := New(ledger, h.host, &fakeJIT{setID: 7}, h.p, nil, WithMonitor(m), WithUsageCheckpoints(h.dir))

	if err := current.Recover(t.Context()); err != nil {
		t.Fatalf("Recover = %v, want the survivor taken on the exit claim", err)
	}

	if got := ledger.claims(); !slices.EqualFunc(got, [][]string{{h.lease.ID}}, slices.Equal) {
		t.Fatalf("the exit claims made were %v, want one of the lease", got)
	}

	if held := current.heldLeases(); !held[h.lease.ID] {
		t.Errorf("the recovery holds %v, want the survivor", held)
	}

	if !m.Measuring(h.name) {
		t.Error("the recovery does not measure the survivor it took on the exit claim; its adoption was not made")
	}

	if len(h.p.destroyAttempts) != 0 {
		t.Errorf("destroyed %v, want nothing", h.p.destroyAttempts)
	}
}

// A RECOVERY WHOSE EXIT CLAIM'S ANSWER WAS NOT READ ADOPTS NOTHING (#2347): it fails on nothing,
// destroys nothing and leaves the instance, whose next take, or the sweep's, asks again.
func TestARecoveryWhoseExitClaimWasNotReadAdoptsNothing(t *testing.T) {
	h := newHandoverHost(t)
	// THE PLANE MOVED IT, but the answer was not read: nothing is taken on what was not read.
	ledger := &claimingLedger{recordingLedger: h.rec, moves: true, err: errors.New("the claim was not answered")}

	first, _ := h.process(t)
	h.launch(t, first)

	h.rec.heldElsewhere.Store(true)

	m := runningMonitor(t, h.root)
	current := New(ledger, h.host, &fakeJIT{setID: 7}, h.p, nil, WithMonitor(m), WithUsageCheckpoints(h.dir))

	if err := current.Recover(t.Context()); err != nil {
		t.Fatalf("Recover = %v, want the instance left for a later take", err)
	}

	if len(ledger.claims()) != 1 {
		t.Errorf("the exit claim was made %d times, want once", len(ledger.claims()))
	}

	if m.Measuring(h.name) {
		t.Error("the recovery adopted an instance whose exit claim's answer it did not read")
	}

	if len(h.p.destroyAttempts) != 0 {
		t.Errorf("destroyed %v, want nothing", h.p.destroyAttempts)
	}
}

// AN EXIT CLAIM WHOSE ANSWER WAS NOT READ KEEPS THE HOLD, AND ASKS AGAIN (#2347): a failure is
// could-not-tell, never "nothing moved", since the plane may have moved the lease here. The hold renews
// nothing and destroys nothing, and the next pass makes the claim again.
func TestAnExitClaimWhoseAnswerWasNotReadKeepsTheHold(t *testing.T) {
	h, ledger, adopter := exitHost(t, false)
	ledger.err = errors.New("one batch of the claim was not answered")

	if err := adopter.Tend(t.Context()); err != nil {
		t.Fatalf("Tend = %v, want the hold kept", err)
	}

	if held := adopter.heldLeases(); !held[h.lease.ID] {
		t.Fatalf("after an exit claim whose answer was not read the process holds %v, want the lease", held)
	}

	if err := adopter.Tend(t.Context()); err != nil {
		t.Fatalf("a second Tend: %v", err)
	}

	if len(ledger.claims()) != 2 {
		t.Errorf("the exit claim was made %d times in two passes, want once each", len(ledger.claims()))
	}

	if len(h.p.destroyAttempts) != 0 {
		t.Errorf("destroyed %v, want nothing", h.p.destroyAttempts)
	}

	for _, e := range h.rec.sent() {
		if strings.HasPrefix(e, "release ") {
			t.Errorf("released the lease: %v", h.rec.sent())
		}
	}
}

// A SWEEP TAKES A QUARANTINED LEASE WHOSE CLAIMANT ENDED ON THE EXIT CLAIM (#2347): the take of its
// runner is answered held elsewhere, the claim moves the lease, and the take is made again and adopts it.
func TestASweepTakesAQuarantinedLeaseWhoseClaimantEnded(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}

	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	jit := &fakeJIT{setID: 7, recoverErr: fmt.Errorf("%w: lease %s", dispatch.ErrHeldElsewhere, lease.ID)}
	ledger := &claimingLedger{recordingLedger: &recordingLedger{Allocator: a}, moves: true,
		onMove: func() { jit.recoverErr = nil }}
	current := New(ledger, host, jit, p, nil)

	instances, err := p.List(t.Context())
	if err != nil || len(instances) != 1 {
		t.Fatalf("the host lists %d instances (%v), want the job's", len(instances), err)
	}

	if err := current.adoptQuarantined(t.Context(), lease.ID, instances[0]); err != nil {
		t.Fatalf("adoptQuarantined = %v, want the lease taken on the exit claim", err)
	}

	if got := ledger.claims(); !slices.EqualFunc(got, [][]string{{lease.ID}}, slices.Equal) {
		t.Fatalf("the exit claims made were %v, want one of the lease", got)
	}

	if len(jit.recoverCalls) != 2 {
		t.Errorf("the runner was taken %d times, want twice: refused, then again on the claim", len(jit.recoverCalls))
	}

	if held := current.heldLeases(); !held[lease.ID] {
		t.Errorf("the sweep holds %v, want the quarantined lease", held)
	}

	if len(p.destroyAttempts) != 0 {
		t.Errorf("destroyed %v, want nothing", p.destroyAttempts)
	}
}
