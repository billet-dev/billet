package alloc

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// lastRequest is the last id freshRequest gave.
var lastRequest atomic.Int64

// freshRequest is a request no other lease of this test process has, for a fixture that
// opens several leases and names none of their jobs: one request has one open lease.
func freshRequest() int64 {
	return 1_000_000 + lastRequest.Add(1)
}

// heldRequestFleet is a fleet with room for several leases of one tier.
func heldRequestFleet(t *testing.T) *Allocator {
	t.Helper()

	return newAllocator(t, Limits{MaxVCPU: 32, MaxMemory: 128 * config.GiB},
		[]config.Tier{tier("small", 4, 16*config.GiB)})
}

// reserveTwo buys two leases of the tier.
func reserveTwo(t *testing.T, a *Allocator) (*Lease, *Lease) {
	t.Helper()

	first, err := a.Reserve(t.Context(), "small")
	if err != nil {
		t.Fatalf("reserve the first lease: %v", err)
	}

	second, err := a.Reserve(t.Context(), "small")
	if err != nil {
		t.Fatalf("reserve the second lease: %v", err)
	}

	return first, second
}

// A REQUEST ANOTHER OPEN LEASE HAS IS REFUSED IN EVERY PHASE BUT THE TERMINAL ONES (#2717):
// each of the others may have a machine behind it, which a second one's completion,
// destroy or force could end.
func TestARequestAnotherOpenLeaseHasIsRefused(t *testing.T) {
	t.Parallel()

	if len(validTransitions) != 10 {
		t.Fatalf("a lease has %d phases; this test was written for 10", len(validTransitions))
	}

	for phase := range validTransitions {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()

			a := heldRequestFleet(t)
			first, second := reserveTwo(t, a)

			if err := a.Assign(t.Context(), first.ID, first.Epoch, 7, 41); err != nil {
				t.Fatalf("assign the first lease: %v", err)
			}

			setPhase(t, a, first.ID, phase)

			err := a.Assign(t.Context(), second.ID, second.Epoch, 7, 41)

			if phase == PhaseDone || phase == PhaseFailed {
				if err != nil {
					t.Fatalf("the first lease is %s and its request is still refused: %v", phase, err)
				}

				return
			}

			held, ok := errors.AsType[*RequestHeldError](err)
			if !ok || !errors.Is(err, ErrRequestHeld) {
				t.Fatalf("the first lease is %s, and assigning its request again answered %v; "+
					"want ErrRequestHeld", phase, err)
			}

			if held.LeaseID != first.ID || held.Phase != phase || held.RequestID != 41 ||
				held.Node == "" || held.Node != first.TargetNode {
				t.Errorf("the refusal names %+v; want lease %s in phase %s on %q", held,
					first.ID, phase, first.TargetNode)
			}

			after, err := a.Lease(t.Context(), second.ID)
			if err != nil || after.Phase != PhaseCapacity || after.RequestID != 0 {
				t.Errorf("the refused lease is %+v, %v; want it still free", after, err)
			}
		})
	}
}

// THE SAME LEASE ASKING AGAIN IS NOT ANOTHER LEASE, nor is one with another request, nor one
// with no request at all.
func TestOnlyAnotherLeasesRequestIsRefused(t *testing.T) {
	t.Parallel()

	a := heldRequestFleet(t)
	first, second := reserveTwo(t, a)

	for range 2 {
		if err := a.Assign(t.Context(), first.ID, first.Epoch, 7, 41); err != nil {
			t.Fatalf("assign the first lease its own request: %v", err)
		}
	}

	if err := a.Assign(t.Context(), second.ID, second.Epoch, 7, 42); err != nil {
		t.Fatalf("assign another request: %v", err)
	}

	third, fourth := reserveTwo(t, a)
	for _, lease := range []*Lease{third, fourth} {
		if err := a.Assign(t.Context(), lease.ID, lease.Epoch, 7, 0); err != nil {
			t.Fatalf("assign no request: %v", err)
		}
	}
}

// TWO LEASES ASKING FOR ONE REQUEST AT ONCE: exactly one gets it, on either engine.
func TestOneOfManyLeasesGetsARequest(t *testing.T) {
	t.Parallel()

	a := heldRequestFleet(t)

	leases := make([]*Lease, 0, 8)

	for range 4 {
		first, second := reserveTwo(t, a)
		leases = append(leases, first, second)
	}

	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		errs  = make([]error, len(leases))
	)

	for i, lease := range leases {
		wg.Go(func() {
			<-start

			errs[i] = a.Assign(t.Context(), lease.ID, lease.Epoch, 7, 41)
		})
	}

	close(start)
	wg.Wait()

	assigned := 0

	for _, err := range errs {
		switch {
		case err == nil:
			assigned++
		case !errors.Is(err, ErrRequestHeld):
			t.Errorf("a lease was refused with %v; want ErrRequestHeld", err)
		}
	}

	if assigned != 1 {
		t.Fatalf("%d leases got one request; want exactly 1", assigned)
	}
}

// AN OPERATOR SEES WHICH HELD LEASE A JOB WAITS FOR: only one whose own job is assigned and
// not begun, by the row GitHub's word ends.
func TestAHeldLeaseSaysAJobWaitsForIt(t *testing.T) {
	t.Parallel()

	a := heldRequestFleet(t)
	set := KeptSet{Target: "acme", ScaleSetID: 5}
	waited, other := reserveTwo(t, a)

	request, err := a.IdentifyDirectJob(t.Context(), "J")
	if err != nil {
		t.Fatalf("identify the job: %v", err)
	}

	if err := a.Assign(t.Context(), waited.ID, waited.Epoch, 7, request); err != nil {
		t.Fatalf("assign the job: %v", err)
	}

	if err := a.Assign(t.Context(), other.ID, other.Epoch, 7, 42); err != nil {
		t.Fatalf("assign another request: %v", err)
	}

	setPhase(t, a, waited.ID, PhaseQuarantine)
	setPhase(t, a, other.ID, PhaseQuarantine)

	if _, err := a.KeepAssignments(t.Context(), set, []KeptAssignment{{JobID: "J", RunID: 7,
		RequestID: request, ReceivedAt: a.now()}}); err != nil {
		t.Fatalf("keep the assignment: %v", err)
	}

	says := func(want map[string]bool) {
		t.Helper()

		held, err := a.Held(t.Context())
		if err != nil || len(held) != 2 {
			t.Fatalf("held leases: %+v, %v; want both", held, err)
		}

		for _, h := range held {
			if h.JobWaiting != want[h.ID] {
				t.Errorf("held lease %s says a job waits: %v; want %v", h.ID, h.JobWaiting, want[h.ID])
			}
		}

		quarantined, err := a.Quarantined(t.Context())
		if err != nil || len(quarantined) != 2 {
			t.Fatalf("quarantined leases: %+v, %v; want both", quarantined, err)
		}

		for _, q := range quarantined {
			if q.JobWaiting != want[q.ID] {
				t.Errorf("quarantined lease %s says a job waits: %v; want %v", q.ID, q.JobWaiting, want[q.ID])
			}
		}
	}

	says(map[string]bool{waited.ID: true})

	if _, err := a.EndKeptAssignments(t.Context(), set, []KeptEnd{{JobID: "J", RunID: 7}}); err != nil {
		t.Fatalf("end the assignment: %v", err)
	}

	says(nil)
}
