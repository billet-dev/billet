package node

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
)

// claimingLedger is the handover host's ledger answering the exit claim (#2347) as the plane does: a
// claim of the lease moves it to the claimant when moves says so, and the lease is then the claimant's,
// renewed as its own.
type claimingLedger struct {
	*recordingLedger

	mu      sync.Mutex
	moves   bool
	claimed [][]string
}

func (l *claimingLedger) ClaimPredecessors(_ context.Context, leaseIDs []string) ([]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.claimed = append(l.claimed, slices.Clone(leaseIDs))
	if !l.moves {
		return nil, nil
	}

	l.heldElsewhere.Store(false)

	return slices.Clone(leaseIDs), nil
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
// elsewhere, the claim moves the lease, and the take is made again and adopts it.
func TestARecoveryTakesASurvivorWhoseClaimantEnded(t *testing.T) {
	h := newHandoverHost(t)
	ledger := &claimingLedger{recordingLedger: h.rec, moves: true}

	first, _ := h.process(t)
	h.launch(t, first)

	h.rec.heldElsewhere.Store(true)

	current := New(ledger, h.host, &fakeJIT{setID: 7}, h.p, nil, WithMonitor(runningMonitor(t, h.root)),
		WithUsageCheckpoints(h.dir))
	if err := current.Recover(t.Context()); err != nil {
		t.Fatalf("Recover = %v, want the survivor taken on the exit claim", err)
	}

	if got := ledger.claims(); !slices.EqualFunc(got, [][]string{{h.lease.ID}}, slices.Equal) {
		t.Fatalf("the exit claims made were %v, want one of the lease", got)
	}

	if held := current.heldLeases(); !held[h.lease.ID] {
		t.Errorf("the recovery holds %v, want the survivor", held)
	}

	if len(h.p.destroyAttempts) != 0 {
		t.Errorf("destroyed %v, want nothing", h.p.destroyAttempts)
	}
}
