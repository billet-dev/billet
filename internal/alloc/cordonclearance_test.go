package alloc

import (
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// cordonAnswer records one answer epyc-1 gave its cordon's clearance, asked now, under the
// fence read now and the cordon in force now.
func cordonAnswer(t *testing.T, a *Allocator, now time.Time, empty bool) {
	t.Helper()

	fence, found, err := a.NodeFenceOf(t.Context(), "epyc-1")
	if err != nil || !found {
		t.Fatalf("NodeFenceOf: %v, %v", found, err)
	}

	cordonAnswerUnder(t, a, now, empty, fence, cordonedAt(t, a))
}

func cordonAnswerUnder(t *testing.T, a *Allocator, now time.Time, empty bool, fence NodeFence, cordon string) {
	t.Helper()

	if err := a.RecordCordonClearance(t.Context(), CordonClearanceObservation{
		Node: "epyc-1", CordonedAt: cordon, Fence: fence, Empty: empty, Running: !empty, AskedAt: now,
	}); err != nil {
		t.Fatalf("RecordCordonClearance: %v", err)
	}
}

func cordonedAt(t *testing.T, a *Allocator) string {
	t.Helper()

	state, err := a.NodeDrainState(t.Context(), "epyc-1")
	if err != nil {
		t.Fatal(err)
	}

	return state.CordonedAt
}

func drainedNow(t *testing.T, a *Allocator) bool {
	t.Helper()

	state, err := a.NodeDrainState(t.Context(), "epyc-1")
	if err != nil {
		t.Fatal(err)
	}

	if state.Drained() != state.Proved {
		t.Fatalf("a host holding nothing reads proved %t and drained %t", state.Proved, state.Drained())
	}

	return state.Drained()
}

// A CORDONED HOST IS DRAINED ONLY ON ITS OWN PROOF (#1673): empty answers to its inventory,
// recorded under its cordon and the fence read before each was asked, spanning the absence
// grace without a break. An answer listing compute, a launch dispatched since the fence was
// read, or a registration since, ends the run; an answer under another cordon is not one.
func TestACordonedHostIsDrainedOnlyOnItsOwnProof(t *testing.T) {
	now := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	a, _ := withdrawingFleet(t, &now)
	ctx := t.Context()

	if err := a.CordonNode(ctx, "epyc-1", "ops@example"); err != nil {
		t.Fatal(err)
	}

	targets, err := a.CordonClearanceTargets(ctx)
	if err != nil || len(targets) != 1 || targets[0].Node != "epyc-1" || targets[0].CordonedAt != cordonedAt(t, a) {
		t.Fatalf("the cordoned hosts to ask are %+v, %v; want epyc-1 under its cordon", targets, err)
	}

	start := now
	cordonAnswer(t, a, now, true)

	now = start.Add(CordonProofSpan - time.Second)
	cordonAnswer(t, a, now, true)
	if drainedNow(t, a) {
		t.Fatal("a run shorter than the grace reads drained")
	}

	now = start.Add(CordonProofSpan)
	cordonAnswer(t, a, now, true)
	if !drainedNow(t, a) {
		t.Fatal("a run spanning the grace does not read drained")
	}

	// A LAUNCH DISPATCHED SINCE THE RUN WAS TAKEN: the run is no proof now, before any answer.
	if _, err := a.BumpDispatch(ctx, "epyc-1"); err != nil {
		t.Fatal(err)
	}
	if drainedNow(t, a) {
		t.Fatal("a run taken before a launch was dispatched still reads drained")
	}

	start = now
	cordonAnswer(t, a, now, true)
	now = start.Add(CordonProofSpan)
	cordonAnswer(t, a, now, true)
	if !drainedNow(t, a) {
		t.Fatal("a run under the new fence spanning the grace does not read drained")
	}

	// AN ANSWER UNDER ANOTHER CORDON IS NOT ONE, even listing compute.
	fence, _, _ := a.NodeFenceOf(ctx, "epyc-1")
	cordonAnswerUnder(t, a, now, false, fence, "2000-01-01T00:00:00Z")
	if !drainedNow(t, a) {
		t.Fatal("an answer under another cordon ended the run")
	}

	// COMPUTE LISTED ENDS IT, and a run starts again from the next empty answer.
	cordonAnswer(t, a, now, false)
	if drainedNow(t, a) {
		t.Fatal("a host that listed compute still reads drained")
	}

	// A LAUNCH DISPATCHED AFTER THE FENCE WAS READ: answers taken under the old fence are
	// no answers, however long they span.
	stale, _, _ := a.NodeFenceOf(ctx, "epyc-1")
	if _, err := a.BumpDispatch(ctx, "epyc-1"); err != nil {
		t.Fatal(err)
	}

	start = now.Add(time.Second)
	now = start
	cordonAnswerUnder(t, a, now, true, stale, cordonedAt(t, a))
	now = start.Add(CordonProofSpan)
	cordonAnswerUnder(t, a, now, true, stale, cordonedAt(t, a))
	if drainedNow(t, a) {
		t.Fatal("answers taken under a fence a launch has since moved prove the host drained")
	}

	start = now
	cordonAnswer(t, a, now, true)
	now = start.Add(CordonProofSpan)
	cordonAnswer(t, a, now, true)
	if !drainedNow(t, a) {
		t.Fatal("a run under the new fence spanning the grace does not read drained")
	}

	// A REGISTRATION SINCE MOVES THE EPOCH, and a proof taken before it is no proof now.
	mustRegister(t, a, NodeRegistration{
		Name: "epyc-1", Provider: config.ProviderDocker, VCPU: 16, Memory: 64 * config.GiB, Incarnation: "p2",
	})
	if drainedNow(t, a) {
		t.Fatal("a proof taken before a registration still reads drained")
	}
}

// A CORDONED HOST THE LEDGER HOLDS IS NOT ASKED, AND ITS ANSWER PROVES NOTHING (#1673): a
// lease on it may still be dispatched; and a resume ends the cordon and its run, so an
// answer to the old cordon recorded after it is not one, and a new cordon starts with none.
func TestACordonedHostTheLedgerHoldsIsNotProvedAndAResumeEndsTheRun(t *testing.T) {
	now := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	a, _ := withdrawingFleet(t, &now)
	ctx := t.Context()

	leases, err := a.Escrow(ctx, "small", 1)
	if err != nil || len(leases) != 1 {
		t.Fatalf("Escrow: %v, %v", leases, err)
	}

	if err := a.CordonNode(ctx, "epyc-1", "ops@example"); err != nil {
		t.Fatal(err)
	}

	if targets, err := a.CordonClearanceTargets(ctx); err != nil || len(targets) != 0 {
		t.Fatalf("a cordoned host holding a lease is asked: %+v, %v", targets, err)
	}

	start := now
	cordonAnswer(t, a, now, true)
	now = start.Add(CordonProofSpan)
	cordonAnswer(t, a, now, true)

	state, err := a.NodeDrainState(ctx, "epyc-1")
	if err != nil {
		t.Fatal(err)
	}
	if state.Proved || state.Drained() {
		t.Fatalf("a cordoned host holding a lease reads %+v, want not proved", state)
	}

	if err := a.Release(ctx, leases[0].ID, leases[0].Epoch, PhaseFailed); err != nil {
		t.Fatal(err)
	}
	if drainedNow(t, a) {
		t.Fatal("answers recorded while a lease held the host prove it drained once the lease closed")
	}

	start = now
	cordonAnswer(t, a, now, true)
	now = start.Add(CordonProofSpan)
	cordonAnswer(t, a, now, true)
	if !drainedNow(t, a) {
		t.Fatal("once its lease closed, a run spanning the grace does not read drained")
	}

	old := cordonedAt(t, a)
	if cleared, err := a.UncordonNode(ctx, "epyc-1"); err != nil || !cleared {
		t.Fatalf("UncordonNode: %v, %v", cleared, err)
	}

	now = now.Add(time.Minute)
	if err := a.CordonNode(ctx, "epyc-1", "ops@example"); err != nil {
		t.Fatal(err)
	}
	if cordonedAt(t, a) == old {
		t.Fatal("a new cordon kept the old cordon's time, so this cannot tell the two apart")
	}
	if drainedNow(t, a) {
		t.Fatal("a new cordon kept the old cordon's proof")
	}

	fence, _, _ := a.NodeFenceOf(ctx, "epyc-1")
	cordonAnswerUnder(t, a, now, true, fence, old)
	now = now.Add(CordonProofSpan)
	cordonAnswerUnder(t, a, now, true, fence, old)
	if drainedNow(t, a) {
		t.Fatal("answers to the old cordon proved the new one")
	}
}
