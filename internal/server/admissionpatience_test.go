package server

import (
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
)

// lineAtOnce has a waiter hold the line from its first refusal, for a test of what the
// line does rather than of when it begins. It follows WithAdmissionOrder.
func lineAtOnce(s *Server) { s.order.patience = 0 }

// A WAITER HOLDS THE LINE ONCE IT HAS BEEN REFUSED FOR LinePatience, from its first
// refusal since it last bought, however often it is refused in between.
func TestAWaiterHoldsNobodyBackUntilItsPatienceEnds(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	at := func(after time.Duration) alloc.TierAdmission {
		return alloc.TierAdmission{CanGrow: true, Nodes: []string{"host-1"}, At: start.Add(after)}
	}
	held := func(t *testing.T, q *admissionQueue, buyer alloc.TierAdmission, want bool, when string) {
		t.Helper()

		_, _, behind := q.heldBy("small", buyer)
		if behind != want || q.mayBuy("small", buyer) == want || slices.Contains(q.ahead("small", buyer), "large") != want {
			t.Errorf("%s: held %v, may buy %v, ahead %v; want the line held %v in each", when, behind,
				q.mayBuy("small", buyer), q.ahead("small", buyer), want)
		}
	}

	q := newAdmissionQueue(config.AdmissionFair)
	q.waits("large", at(0))
	held(t, q, at(LinePatience-time.Second), false, "just inside the patience")
	q.waits("large", at(LinePatience-time.Second))
	held(t, q, at(LinePatience), true, "once it has passed, refused again just before")

	q.bought("large")
	q.waits("large", at(time.Hour))
	held(t, q, at(time.Hour+LinePatience-time.Second), false, "refused after buying")
	held(t, q, at(time.Hour+LinePatience), true, "refused for its patience after buying")

	// TAKEN OUT OF THE LINE WITH ITS DEMAND UNMET, it does not wait its patience again; served
	// or bought meanwhile, it does.
	for name, tc := range map[string]struct {
		meanwhile func(q *admissionQueue)
		held      bool
	}{
		"stepped out and back":     {func(*admissionQueue) {}, true},
		"stepped out twice":        {func(q *admissionQueue) { q.waits("large", at(time.Minute)); q.steppedOut("large") }, true},
		"stepped out, then served": {func(q *admissionQueue) { q.served("large") }, false},
		"stepped out, then bought": {func(q *admissionQueue) { q.bought("large") }, false},
	} {
		q = newAdmissionQueue(config.AdmissionFair)
		q.waits("large", at(0))
		q.steppedOut("large")
		held(t, q, at(LinePatience), false, name+", while out of it")
		tc.meanwhile(q)
		q.waits("large", at(LinePatience))
		held(t, q, at(LinePatience), tc.held, name)
	}

	// A LATER READ THAT FAILED HOLDS THE LINE AT ONCE, and one that succeeds after it goes on
	// from the first refusal.
	q = newAdmissionQueue(config.AdmissionFair)
	q.waits("large", at(0))
	q.waits("large", alloc.TierAdmission{CanGrow: true, Nodes: []string{"host-1"}})
	held(t, q, at(time.Second), true, "a waiter whose last read failed")
	q.waits("large", at(2*time.Second))
	held(t, q, at(LinePatience-time.Second), false, "read again, inside its patience")
	held(t, q, at(LinePatience), true, "read again, past it")
	held(t, q, at(-time.Second), true, "a clock that went back")

	// WHAT COULD NOT BE READ HOLDS THE LINE, on either side.
	held(t, q, alloc.TierAdmission{CanGrow: true, Nodes: []string{"host-1"}}, true, "a buyer nobody could read")
	q = newAdmissionQueue(config.AdmissionFair)
	q.waits("large", alloc.TierAdmission{CanGrow: true, Nodes: []string{"host-1"}})
	held(t, q, at(0), true, "a waiter nobody could read")
	q = newAdmissionQueue(config.AdmissionFair)
	q.waitsOnLaunches("large", at(0))
	held(t, q, at(0), true, "a waiter on its own launches, never refused")
}

// NOT BETWEEN WEIGHTED TARGETS, whose shares the line keeps, though within one; and not
// under hold, which keeps a host rather than the line.
func TestTheLinesPatienceIsNotForWeightedTargetsOrHold(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	where := func(target string, ranks map[string]float64) alloc.TierAdmission {
		return alloc.TierAdmission{CanGrow: true, Nodes: []string{"host-1"}, VCPU: 4, Memory: 8 * config.GiB, At: now,
			Target: target, TargetRank: ranks}
	}
	ranks := map[string]float64{"a": 1, "b": 1}
	for name, tc := range map[string]struct {
		order         config.AdmissionOrder
		waiter, buyer map[string]float64
		target        string
		held          bool
	}{
		"fair":                     {config.AdmissionFair, nil, nil, "b", false},
		"weights, within a target": {config.AdmissionFair, ranks, ranks, "a", false},
		"weights between targets":  {config.AdmissionFair, ranks, ranks, "b", true},
		"weights only the buyer":   {config.AdmissionFair, nil, ranks, "b", true},
		"weights only the wait":    {config.AdmissionFair, ranks, nil, "b", true},
		"hold, with no host":       {config.AdmissionHold, nil, nil, "b", true},
	} {
		q := newAdmissionQueue(tc.order)
		q.waits("large", where("a", tc.waiter))
		if _, _, held := q.heldBy("small", where(tc.target, tc.buyer)); held != tc.held {
			t.Errorf("%s: a waiter just refused held the line %v, want %v", name, held, tc.held)
		}
	}
}

// THE LISTENERS KEEP IT, on the allocator's clock: a small job takes freed room while the
// large tier has only begun to wait, and the next room is held once it has waited.
func TestFreedRoomIsHeldOnceALargeShapeHasWaited(t *testing.T) {
	t.Parallel()

	now := time.Now()
	tiers := contenders()
	a, err := alloc.New(openState(t), alloc.Limits{MaxVCPU: 8, MaxMemory: 64 * config.GiB}, tiers,
		alloc.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	registerHost(t, a)
	log := &launchLog{}
	s := New(a, nil, tiers, "patience-test", nil, WithNodeRunner(log), WithAdmissionOrder(config.AdmissionFair))
	small := NewListener(a, tiers[0].Label, &fakeSession{}, s.listenerOpts(nil)...)
	large := NewListener(a, tiers[1].Label, &fakeSession{}, s.listenerOpts(nil)...)

	reconcile := func(l *Listener, want int) {
		t.Helper()

		if err := l.reconcilePool(t.Context(), want); err != nil {
			t.Fatalf("reconcile %s: %v", l.tier, err)
		}
	}
	reconcile(small, 2)
	reconcile(large, 1)
	freeOneLease(t, a)
	now = now.Add(LinePatience - time.Second)
	reconcile(small, 2)
	if got := log.tiers(); len(got) != 3 || got[2] != "a-small" {
		t.Fatalf("started %v; want the small tier let into the room before the large one has waited", got)
	}

	// ITS HOSTS TAKEN AWAY AND GIVEN BACK between, it does not wait its patience again.
	hosts := []string{"sealed-host-docker", "sealed-host-firecracker", "sealed-host-tart"}
	for _, host := range hosts {
		if err := a.CordonNode(t.Context(), host, "test"); err != nil {
			t.Fatal(err)
		}
	}
	reconcile(large, 1)
	if _, _, waiting := s.order.waitingSince("b-large"); waiting {
		t.Fatal("the large tier is in the line with no host to run on")
	}
	for _, host := range hosts {
		if _, err := a.UncordonNode(t.Context(), host); err != nil {
			t.Fatal(err)
		}
	}
	reconcile(large, 1)
	freeOneLease(t, a)
	now = now.Add(time.Second)
	reconcile(small, 2)
	if got := log.tiers(); len(got) != 3 {
		t.Fatalf("started %v; want the room held once the large tier has waited", got)
	}
	freeOneLease(t, a)
	reconcile(large, 1)
	if got := log.tiers(); len(got) != 4 || got[3] != "b-large" {
		t.Errorf("started %v; want the large tier in the room held for it", got)
	}
}
