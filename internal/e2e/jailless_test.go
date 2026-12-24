package e2e

import (
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/fakeactions"
	"github.com/billet-dev/billet/internal/provider"
)

// A GUEST NO LIST SHOWS HOLDS ITS CAPACITY UNTIL IT HAS ENDED (#2574).
//
// A job's guest runs and its jail is taken from under it, so its backend lists nothing for it. Its node
// process ends and another starts, and its lease passes its expiry and then the whole grace after which a
// report that leaves it out frees it. The new process's reports name it, so its capacity stays charged and
// nothing adopts it; and once the guest's process has ended, the next report frees it.
func TestAGuestNoListShowsKeepsItsCapacityAcrossARestart(t *testing.T) {
	const requestID = 7301

	clock := &offsetClock{}
	s, _, gate := simulatedStack(t, overTheWire, withClock(clock.now))

	s.plane.queue(fakeactions.StatisticsJSON(1, 0),
		fakeactions.JobJSON("JobAvailable", requestID, "push", simulatedTier))

	stop := s.run(t)
	defer stop()

	waitUntil(t, "billet to bid for the available job", func() bool { return len(s.plane.acquiredIDs()) > 0 })

	s.plane.queue(fakeactions.StatisticsJSON(0, 1),
		fakeactions.JobJSON("JobAssigned", requestID, "push", simulatedTier))

	name := s.awaitOneRunning(t)[0]

	leaseID, ours := provider.LeaseOf(name)
	if !ours {
		t.Fatalf("instance %q does not carry a lease", name)
	}

	charged := func(when string) *alloc.Lease {
		t.Helper()

		lease, err := s.alloc.Lease(t.Context(), leaseID)
		if err != nil {
			t.Fatalf("%s: the lease of a guest that still runs is %v, so its capacity is sold again", when, err)
		}

		if lease.Phase.Terminal() || lease.VCPU == 0 {
			t.Fatalf("%s: the lease of a guest that still runs is %s with %d vCPU charged", when, lease.Phase, lease.VCPU)
		}

		return lease
	}

	// THE NODE'S SECOND SIGNAL HANDS ITS JOB OVER as it stops, leaving it running.
	s.hurryOnce.Do(func() { close(s.hurry) })
	s.stopNode()
	gate.loseJail(name)

	// PAST ITS EXPIRY, quarantined, which the reaper does on its own tick.
	clock.advance(s.alloc.LeaseTTL() + time.Minute)
	waitUntil(t, "the lease to be quarantined", func() bool {
		return charged("after its expiry").Phase == alloc.PhaseQuarantine
	})

	// AND PAST THE GRACE, after which a report that leaves it out frees it.
	clock.advance(10 * time.Minute)

	hurry := make(chan struct{})
	np := s.firstNode
	np.provider, np.hurry = gate, hurry
	replacement := startNodeLoop(t, testLogger(t), s.wireAddr, np)

	// BEFORE ITS STOP, whose drain would wait for the runner the freed capacity is given to.
	t.Cleanup(func() { close(hurry) })

	waitUntil(t, "the replacement to be the one the plane talks to", func() bool {
		return s.wire.CurrentIncarnationForTest(s.node) == replacement.incarnation
	})

	// SWEPT AGAIN AND AGAIN, each sweep listing once and a guest's name asked beside it.
	lists, asked := gate.inventoryReads.Load(), gate.lostAsked.Load()
	waitUntil(t, "the replacement's next sweeps", func() bool {
		return gate.inventoryReads.Load() >= lists+3 && gate.lostAsked.Load() >= asked+3
	})

	if lease := charged("after the replacement's sweeps"); lease.Phase != alloc.PhaseQuarantine {
		t.Errorf("the lease is %s after the replacement's sweeps, want it left quarantined and not adopted", lease.Phase)
	}

	if held := replacement.runner.CustodyLeases(); len(held) != 0 {
		t.Errorf("the replacement took custody of %v, a guest it can neither stop nor watch", held)
	}

	// AND IT IS NOT IDLE, which a drain would read as a host it may take apart.
	if !replacement.runner.Holding() || replacement.runner.Idle() {
		t.Error("the replacement calls itself idle with a guest that still runs here")
	}

	// ONLY ITS PROCESS'S END FREES IT.
	gate.endLost(t)
	waitUntil(t, "the lease to be freed once its guest ended", func() bool {
		_, err := s.alloc.Lease(t.Context(), leaseID)

		return errors.Is(err, alloc.ErrLeaseNotFound)
	})
}
