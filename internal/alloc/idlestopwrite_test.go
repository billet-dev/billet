package alloc

import (
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// idleStopAllocator is an allocator on clock whose process holds the controller claim when
// claimed says so, with one registered host, host-a.
func idleStopAllocator(t *testing.T, claimed bool, clock *keepAliveClock) *Allocator {
	t.Helper()

	db, _ := openTestLedgerPair(t, true)

	a, err := New(db, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil, WithClock(clock.Now))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if claimed {
		if _, err := db.ClaimController(t.Context(), "incumbent", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); err != nil {
			t.Fatalf("ClaimController: %v", err)
		}
	}

	if _, err := a.RegisterNode(t.Context(), testRegistration("host-a", config.ProviderDocker)); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	return a
}

// cordonsOf reads a's cordons, failing the test on a read that fails.
func cordonsOf(t *testing.T, a *Allocator) []CordonedNode {
	t.Helper()

	cordons, err := a.CordonedNodes(t.Context())
	if err != nil {
		t.Fatalf("CordonedNodes: %v", err)
	}

	return cordons
}

// recordOf reads a's idle stop, failing the test on a read that fails.
func recordOf(t *testing.T, a *Allocator) (IdleStop, bool) {
	t.Helper()

	st, found, err := a.RecordedIdleStop(t.Context())
	if err != nil {
		t.Fatalf("RecordedIdleStop: %v", err)
	}

	return st, found
}

var idleWriteNow = time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC)

var idlePlan = IdleStopPlan{
	Node: "host-a", Schedule: "dev-wake-1", Group: "dev-group", Instance: "i-0123456789abcdef0", BootID: "boot-1",
	WakeAt: time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC),
}

// AN IDLE STOP TAKES ITS OWN CORDON WITH ITS RECORD (#2256 part B2): one transaction cordons its
// node under the idle stop's actor and records what it will do at the controller's epoch; a
// second while one is recorded is refused; its phases move only forward, one at a time, from
// the phase recorded; and its end lifts its cordon and forgets it, once.
func TestAnIdleStopTakesItsOwnCordonWithItsRecord(t *testing.T) {
	t.Parallel()

	a := idleStopAllocator(t, true, &keepAliveClock{now: idleWriteNow})
	ctx := t.Context()

	st, err := a.BeginIdleStop(ctx, idlePlan)
	if err != nil {
		t.Fatalf("BeginIdleStop: %v", err)
	}

	if st.Phase != IdleStopCordoned || st.Node != "host-a" || st.Group != "dev-group" || st.CordonedAt == "" ||
		st.BeganAt != st.CordonedAt ||
		st.Epoch <= 0 || st.Epoch != a.ControllerEpoch() || !st.WakeAt.Equal(idlePlan.WakeAt) {
		t.Fatalf("the stop begun reads %+v", st)
	}

	cordons, err := a.CordonedNodes(ctx)
	if err != nil || len(cordons) != 1 || cordons[0].Name != "host-a" || cordons[0].CordonedAt != st.CordonedAt ||
		cordons[0].CordonActor != IdleStopActor {
		t.Fatalf("the cordons read %+v, %v; want host-a's, the idle stop's own", cordons, err)
	}

	recorded, found, err := a.RecordedIdleStop(ctx)
	if err != nil || !found || recorded != st {
		t.Fatalf("the record reads %+v (%t, %v), want %+v", recorded, found, err, st)
	}

	if _, err := a.BeginIdleStop(ctx, idlePlan); !errors.Is(err, ErrIdleStopUnderWay) {
		t.Errorf("a second stop: %v, want ErrIdleStopUnderWay", err)
	}

	if _, err := a.AdvanceIdleStop(ctx, st, IdleStopStopAsked); !errors.Is(err, ErrIdleStopGone) {
		t.Errorf("a stop skipping its wake: %v, want refused", err)
	}

	written, err := a.AdvanceIdleStop(ctx, st, IdleStopWakeWritten)
	if err != nil || written.Phase != IdleStopWakeWritten {
		t.Fatalf("AdvanceIdleStop to its wake: %+v, %v", written, err)
	}

	if _, err := a.AdvanceIdleStop(ctx, st, IdleStopWakeWritten); !errors.Is(err, ErrIdleStopGone) {
		t.Errorf("an advance from a phase no longer recorded: %v, want ErrIdleStopGone", err)
	}

	if _, err := a.AdvanceIdleStop(ctx, written, IdleStopCordoned); !errors.Is(err, ErrIdleStopGone) {
		t.Errorf("a stop moved back: %v, want refused", err)
	}

	asked, err := a.AdvanceIdleStop(ctx, written, IdleStopStopAsked)
	if err != nil || asked.Phase != IdleStopStopAsked {
		t.Fatalf("AdvanceIdleStop to its ask: %+v, %v", asked, err)
	}

	if recorded, _ := recordOf(t, a); recorded.Phase != IdleStopStopAsked {
		t.Errorf("the record's phase reads %q", recorded.Phase)
	}

	lifted, err := a.EndIdleStop(ctx, asked)
	if err != nil || !lifted {
		t.Fatalf("EndIdleStop: %t, %v; want its cordon lifted", lifted, err)
	}

	if cordons := cordonsOf(t, a); len(cordons) != 0 {
		t.Errorf("after its end the cordons read %+v", cordons)
	}

	if _, found := recordOf(t, a); found {
		t.Error("after its end the stop is still recorded")
	}

	if _, err := a.EndIdleStop(ctx, asked); !errors.Is(err, ErrIdleStopGone) {
		t.Errorf("a second end: %v, want ErrIdleStopGone", err)
	}
}

// A NODE CORDONED ALREADY REFUSES AN IDLE STOP, which writes nothing: the operator's cordon
// stays theirs, and no stop is recorded. So do a host never registered, a plan that names too
// little, and a process that holds no controller claim.
func TestAnIdleStopIsRefusedWhereItCannotTakeItsOwnCordon(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	a := idleStopAllocator(t, true, &keepAliveClock{now: idleWriteNow})
	if err := a.CordonNode(ctx, "host-a", "operator"); err != nil {
		t.Fatalf("CordonNode: %v", err)
	}

	if _, err := a.BeginIdleStop(ctx, idlePlan); !errors.Is(err, ErrIdleStopRefused) {
		t.Errorf("a stop of a cordoned node: %v, want ErrIdleStopRefused", err)
	}

	if cordons := cordonsOf(t, a); len(cordons) != 1 || cordons[0].CordonActor != "operator" {
		t.Errorf("the operator's cordon reads %+v after a refused stop", cordons)
	}

	if _, found := recordOf(t, a); found {
		t.Error("a refused stop was recorded")
	}

	b := idleStopAllocator(t, true, &keepAliveClock{now: idleWriteNow})

	unknown := idlePlan
	unknown.Node = "host-z"

	thin := idlePlan
	thin.BootID = ""

	for name, plan := range map[string]IdleStopPlan{"an unknown host": unknown, "no boot": thin} {
		if _, err := b.BeginIdleStop(ctx, plan); !errors.Is(err, ErrIdleStopRefused) {
			t.Errorf("a stop of %s: %v, want ErrIdleStopRefused", name, err)
		}
	}

	if _, err := idleStopAllocator(t, false, &keepAliveClock{now: idleWriteNow}).BeginIdleStop(ctx, idlePlan); !errors.Is(err, ErrIdleStopRefused) {
		t.Errorf("a stop by a process that is not the controller: %v, want ErrIdleStopRefused", err)
	}

	if cordons := cordonsOf(t, b); len(cordons) != 0 {
		t.Errorf("refused stops left the cordons %+v", cordons)
	}
}

// AN IDLE STOP'S END LIFTS ITS OWN CORDON ALONE: one an operator lifted and took again is the
// operator's, even at the same instant, and stays, while the stop is forgotten.
func TestAnIdleStopsEndLiftsOnlyItsOwnCordon(t *testing.T) {
	t.Parallel()

	a := idleStopAllocator(t, true, &keepAliveClock{now: idleWriteNow})
	ctx := t.Context()

	st, err := a.BeginIdleStop(ctx, idlePlan)
	if err != nil {
		t.Fatalf("BeginIdleStop: %v", err)
	}

	if _, err := a.UncordonNode(ctx, "host-a"); err != nil {
		t.Fatalf("UncordonNode: %v", err)
	}

	// THE SAME INSTANT ON THE CLOCK: the operator's cordon is told from the stop's by its actor.

	if err := a.CordonNode(ctx, "host-a", "operator"); err != nil {
		t.Fatalf("CordonNode: %v", err)
	}

	lifted, err := a.EndIdleStop(ctx, st)
	if err != nil || lifted {
		t.Fatalf("EndIdleStop over an operator's cordon: %t, %v; want nothing lifted", lifted, err)
	}

	if cordons := cordonsOf(t, a); len(cordons) != 1 || cordons[0].CordonActor != "operator" {
		t.Errorf("the operator's cordon reads %+v after the stop's end", cordons)
	}

	if _, found := recordOf(t, a); found {
		t.Error("the stop is still recorded after its end")
	}
}

// AN IDLE STOP MOVES ONLY WHILE ITS OWN CORDON STANDS: one an operator lifted, or replaced with
// theirs, goes no further, and its phase stays as recorded.
func TestAnIdleStopMovesOnlyWhileItsCordonStands(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(t *testing.T, a *Allocator){
		"lifted": func(t *testing.T, a *Allocator) {
			t.Helper()

			if _, err := a.UncordonNode(t.Context(), "host-a"); err != nil {
				t.Fatalf("UncordonNode: %v", err)
			}
		},
		"replaced": func(t *testing.T, a *Allocator) {
			t.Helper()

			if _, err := a.UncordonNode(t.Context(), "host-a"); err != nil {
				t.Fatalf("UncordonNode: %v", err)
			}

			if err := a.CordonNode(t.Context(), "host-a", "operator"); err != nil {
				t.Fatalf("CordonNode: %v", err)
			}
		},
	} {
		a := idleStopAllocator(t, true, &keepAliveClock{now: idleWriteNow})

		st, err := a.BeginIdleStop(t.Context(), idlePlan)
		if err != nil {
			t.Fatalf("BeginIdleStop: %v", err)
		}

		change(t, a)

		if _, err := a.AdvanceIdleStop(t.Context(), st, IdleStopWakeWritten); !errors.Is(err, ErrIdleStopGone) {
			t.Errorf("a stop whose cordon was %s moved on: %v", name, err)
		}

		if recorded, _ := recordOf(t, a); recorded.Phase != IdleStopCordoned {
			t.Errorf("a stop whose cordon was %s reads phase %q", name, recorded.Phase)
		}
	}
}

// AN OPERATOR'S RESUME LEAVES THE CORDON OF A STOP EC2 WAS ASKED FOR (#2256): lifted, the host
// would take a session the stop then ends. Before the ask the resume lifts it, which ends the
// stop; and the stop's own end lifts it whatever its phase.
func TestAResumeLeavesTheCordonOfAStopEC2WasAskedFor(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	a := idleStopAllocator(t, true, &keepAliveClock{now: idleWriteNow})

	st, err := a.BeginIdleStop(ctx, idlePlan)
	if err != nil {
		t.Fatalf("BeginIdleStop: %v", err)
	}

	if st, err = a.AdvanceIdleStop(ctx, st, IdleStopWakeWritten); err != nil {
		t.Fatalf("AdvanceIdleStop: %v", err)
	}

	if st, err = a.AdvanceIdleStop(ctx, st, IdleStopStopAsked); err != nil {
		t.Fatalf("AdvanceIdleStop: %v", err)
	}

	for _, at := range []string{"", st.CordonedAt} {
		if _, err := a.UncordonNodeAt(ctx, "host-a", at); !errors.Is(err, ErrIdleStopHoldsCordon) {
			t.Errorf("a resume (cordoned at %q) of a stop EC2 was asked for: %v, want ErrIdleStopHoldsCordon", at, err)
		}
	}

	// A RESUME OF ANOTHER CORDON is answered as one, lifting nothing, never refused.
	if lifted, err := a.UncordonNodeAt(ctx, "host-a", "2026-01-01T00:00:00Z"); err != nil || lifted {
		t.Errorf("a resume of another cordon during the stop: %t, %v; want nothing lifted and no error", lifted, err)
	}

	if cordons := cordonsOf(t, a); len(cordons) != 1 || cordons[0].CordonedAt != st.CordonedAt {
		t.Fatalf("the stop's cordon reads %+v after a refused resume", cordons)
	}

	if lifted, err := a.EndIdleStop(ctx, st); err != nil || !lifted {
		t.Fatalf("EndIdleStop: %t, %v; want its own end to lift it", lifted, err)
	}

	b := idleStopAllocator(t, true, &keepAliveClock{now: idleWriteNow})

	early, err := b.BeginIdleStop(ctx, idlePlan)
	if err != nil {
		t.Fatalf("BeginIdleStop: %v", err)
	}

	if lifted, err := b.UncordonNode(ctx, "host-a"); err != nil || !lifted {
		t.Fatalf("a resume before the stop asked EC2: %t, %v; want it lifted", lifted, err)
	}

	if _, err := b.AdvanceIdleStop(ctx, early, IdleStopWakeWritten); !errors.Is(err, ErrIdleStopGone) {
		t.Errorf("a stop whose cordon an operator lifted moved on: %v", err)
	}
}
