package alloc

import (
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// AN OPERATOR'S CORDON TAKES A HOST OUT OF PLACEMENT AND KEEPS IT OUT THROUGH EVERY
// REGISTRATION, until resume puts it back (#1673). The assertion is the tier's headroom,
// which is what placement reads, not the column; the host stays live for the work it has.
func TestACordonSurvivesRegistrationUntilResume(t *testing.T) {
	now := time.Now().UTC()
	a, _ := withdrawingFleet(t, &now)

	if headroom(t, a, "small") == 0 {
		t.Fatal("the tier advertises nothing before the cordon, so this proves nothing")
	}

	if err := a.CordonNode(t.Context(), "epyc-1", "ops@example"); err != nil {
		t.Fatalf("CordonNode: %v", err)
	}
	if got := headroom(t, a, "small"); got != 0 {
		t.Errorf("headroom on a cordoned host = %d, want 0", got)
	}
	if !nodeLive(t, a, "epyc-1") {
		t.Error("a cordon took the host out of contact; its running work still needs it")
	}

	// A PROCESS RESTARTING MID-DRAIN registers again, and is still not placed on.
	mustRegister(t, a, NodeRegistration{
		Name: "epyc-1", Provider: config.ProviderDocker, VCPU: 16, Memory: 64 * config.GiB, Incarnation: "p2",
	})
	if got := headroom(t, a, "small"); got != 0 {
		t.Errorf("a cordoned host that registered again is placed on (headroom %d)", got)
	}

	state, err := a.NodeDrainState(t.Context(), "epyc-1")
	if err != nil {
		t.Fatal(err)
	}
	if !state.Cordoned || state.CordonActor != "ops@example" || state.CordonedAt == "" {
		t.Fatalf("the cordon reads %+v, want it held by ops@example", state)
	}
	first := state.CordonedAt

	// A DRAIN ASKED AGAIN KEEPS THE FIRST CORDON.
	now = now.Add(time.Hour)
	if err := a.CordonNode(t.Context(), "epyc-1", "someone-else"); err != nil {
		t.Fatal(err)
	}
	if state, err := a.NodeDrainState(t.Context(), "epyc-1"); err != nil || state.CordonedAt != first ||
		state.CordonActor != "ops@example" {
		t.Fatalf("a second cordon moved the first: %+v, %v", state, err)
	}

	cordoned, err := a.CordonedNodes(t.Context())
	if err != nil || len(cordoned) != 1 || cordoned[0].Name != "epyc-1" {
		t.Fatalf("the cordoned hosts are %+v, %v", cordoned, err)
	}

	cleared, err := a.UncordonNode(t.Context(), "epyc-1")
	if err != nil || !cleared {
		t.Fatalf("UncordonNode answered %v, %v", cleared, err)
	}
	if headroom(t, a, "small") == 0 {
		t.Error("a resumed host is still not placed on")
	}
	if cleared, err := a.UncordonNode(t.Context(), "epyc-1"); err != nil || cleared {
		t.Fatalf("resuming a host not cordoned answered %v, %v", cleared, err)
	}
	if cordoned, err := a.CordonedNodes(t.Context()); err != nil || len(cordoned) != 0 {
		t.Fatalf("a resumed host is still listed cordoned: %+v, %v", cordoned, err)
	}
}

// A HOST NEVER REGISTERED, OR DECOMMISSIONED, CANNOT BE CORDONED; A FORCED DECOMMISSION KEEPS
// A CORDON, so a host only briefly unreachable that registers again is still not placed on
// until resume (#1673). A proved decommission's clearing is the query's CASE on
// decommission_proven, which a force cannot reach here.
func TestACordonNeedsAMemberAndSurvivesAForcedDecommission(t *testing.T) {
	now := time.Now().UTC()
	a, _ := withdrawingFleet(t, &now)

	if err := a.CordonNode(t.Context(), "nobody", "ops"); !errors.Is(err, ErrNodeNotCordonable) {
		t.Fatalf("cordoning a host never registered answered %v", err)
	}

	if err := a.CordonNode(t.Context(), "epyc-1", "ops"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Decommission(t.Context(), DecommissionRequest{Node: "epyc-1", Force: true, Actor: "ops"}); err != nil {
		t.Fatalf("Decommission: %v", err)
	}
	if err := a.CordonNode(t.Context(), "epyc-1", "ops"); !errors.Is(err, ErrNodeNotCordonable) {
		t.Fatalf("cordoning a decommissioned host answered %v", err)
	}

	mustRegister(t, a, NodeRegistration{
		Name: "epyc-1", Provider: config.ProviderDocker, VCPU: 16, Memory: 64 * config.GiB, Incarnation: "p3",
	})
	if got := headroom(t, a, "small"); got != 0 {
		t.Errorf("a host registered again after a forced decommission lost its cordon (headroom %d)", got)
	}

	if cleared, err := a.UncordonNode(t.Context(), "epyc-1"); err != nil || !cleared {
		t.Fatalf("resuming it answered %v, %v", cleared, err)
	}
	if headroom(t, a, "small") == 0 {
		t.Error("the host resumed after a forced decommission is still not placed on")
	}
}

// A HOST'S DRAIN STATE COUNTS ITS OUTSTANDING LEASES, AND IS NEVER DRAINED ON THE LEDGER'S WORD:
// a host holding nothing that has proved nothing is not drained.
func TestANodesDrainStateCountsWhatItHolds(t *testing.T) {
	now := time.Now().UTC()
	a, _ := withdrawingFleet(t, &now)

	state, err := a.NodeDrainState(t.Context(), "epyc-1")
	if err != nil {
		t.Fatal(err)
	}
	if state.Drained() || state.Proved || state.Leases != 0 || state.Cordoned {
		t.Fatalf("an idle host that proved nothing reads %+v, want no lease, not cordoned, and not drained", state)
	}

	if leases, err := a.Escrow(t.Context(), "small", 1); err != nil || len(leases) != 1 {
		t.Fatalf("Escrow: %v, %v", leases, err)
	}
	state, err = a.NodeDrainState(t.Context(), "epyc-1")
	if err != nil {
		t.Fatal(err)
	}
	if state.Drained() || state.Leases != 1 {
		t.Fatalf("a host holding a lease reads %+v, want one lease and not drained", state)
	}

	if _, err := a.NodeDrainState(t.Context(), "nobody"); err == nil {
		t.Fatal("the drain state of a host never registered answered nothing wrong")
	}

	if (NodeDrain{Proved: true, Computes: []NodeCompute{{ID: "c1", Kind: "workspace"}}}).Drained() {
		t.Fatal("a host holding a workspace compute and no lease reads drained")
	}
	if (NodeDrain{Proved: true, Leases: 1}).Drained() {
		t.Fatal("a host holding a lease reads drained")
	}
	if !(NodeDrain{Proved: true}).Drained() {
		t.Fatal("a host holding nothing that proved it is not drained")
	}
}

// A CORDON ANSWERS WHETHER IT TOOK THE HOST OR FOUND IT TAKEN, AND A RESUME NAMING A CORDON
// LIFTS THAT ONE ALONE (#1673): the host role lifts only the cordon it took, by the time this
// answered, so a cordon taken before it, or after a resume since, is left.
func TestACordonSaysWhoseItIsAndAResumeLiftsOnlyTheOneNamed(t *testing.T) {
	now := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	a, _ := withdrawingFleet(t, &now)
	ctx := t.Context()

	first, err := a.Cordon(ctx, "epyc-1", "role@controller")
	if err != nil || first.Already || first.Actor != "role@controller" || first.CordonedAt == "" {
		t.Fatalf("a first cordon answered %+v, %v; want one this call took", first, err)
	}

	// THE SAME ACTOR WITHIN ONE CLOCK TICK finds its own cordon standing, never takes it again.
	same, err := a.Cordon(ctx, "epyc-1", "role@controller")
	if err != nil || !same.Already || same.CordonedAt != first.CordonedAt {
		t.Fatalf("the same actor's cordon at the same time answered %+v, %v; want the first standing", same, err)
	}

	now = now.Add(time.Minute)
	second, err := a.Cordon(ctx, "epyc-1", "ops@example")
	if err != nil || !second.Already || second.CordonedAt != first.CordonedAt || second.Actor != "role@controller" {
		t.Fatalf("a second cordon answered %+v, %v; want the first standing", second, err)
	}

	if cleared, err := a.UncordonNodeAt(ctx, "epyc-1", "2026-12-09T07:00:00Z"); err != nil || cleared {
		t.Fatalf("a resume naming another cordon answered %v, %v; want it left", cleared, err)
	}
	if headroom(t, a, "small") != 0 {
		t.Fatal("a resume naming another cordon put the host back into placement")
	}

	if cleared, err := a.UncordonNodeAt(ctx, "epyc-1", first.CordonedAt); err != nil || !cleared {
		t.Fatalf("a resume naming the cordon taken answered %v, %v; want it lifted", cleared, err)
	}
	if headroom(t, a, "small") == 0 {
		t.Fatal("a resume of the cordon taken left the host out of placement")
	}

	// A NEW CORDON SINCE IS ANOTHER: the old one's time lifts nothing.
	now = now.Add(time.Minute)
	third, err := a.Cordon(ctx, "epyc-1", "ops@example")
	if err != nil || third.Already || third.CordonedAt == first.CordonedAt {
		t.Fatalf("a cordon after a resume answered %+v, %v; want a new one", third, err)
	}
	if cleared, err := a.UncordonNodeAt(ctx, "epyc-1", first.CordonedAt); err != nil || cleared {
		t.Fatalf("the old cordon's time answered %v, %v; want the new cordon left", cleared, err)
	}
}
