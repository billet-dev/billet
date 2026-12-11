package nodeplane

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// answerPoolAsk plays a node answering the inventory it was handed for a pool release:
// it must be an inventory under wantID.
func answerPoolAsk(t *testing.T, p *Plane, node, wantID string, instances []string) {
	t.Helper()

	cmd, took, err := p.Poll(t.Context(), node, "")
	if err != nil || !took {
		t.Fatalf("%s was not asked: took %v, %v", node, took, err)
	}
	if cmd.Kind != nodeapi.CommandInventory || cmd.BarrierID != wantID {
		t.Fatalf("%s was asked %+v, want an inventory for %s", node, cmd, wantID)
	}
	if err := p.Result(node, "", nodeapi.CommandResult{
		ID: cmd.ID, OK: true, BarrierID: cmd.BarrierID, Instances: instances,
	}); err != nil {
		t.Fatalf("Result: %v", err)
	}
}

// untilPoolAskDone waits until order's ask is no longer out: its answer is recorded
// before the ask lets go of its claim, so receiving the answer does not say it has.
func untilPoolAskDone(t *testing.T, p *Plane, order string) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for {
		p.poolMu.Lock()
		out := p.poolInFlight[order]
		p.poolMu.Unlock()

		if !out {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the ask of %s never finished", order)
		}

		time.Sleep(time.Millisecond)
	}
}

// agePoolAsk makes order's last ask a round old, so the next schedule asks it again.
func agePoolAsk(p *Plane, order string) {
	p.poolMu.Lock()
	defer p.poolMu.Unlock()

	p.poolAskedAt[order] = time.Now().Add(-barrierRound)
}

// A POOL RELEASE ASKS ITS NODE WITHOUT THE DEPLOYMENT'S BARRIER (ADR-030): with no drain
// waiting, the clearance loop asks the connected node of each release what it runs,
// under the release's own id, and records the answer against the fence read before the
// question: empty, or compute listed. A node not connected is not asked; a schedule
// inside the round asks nothing, and the first after it asks again.
func TestAPoolReleaseAsksItsNodeWithoutTheDeploymentsBarrier(t *testing.T) {
	t.Parallel()

	store := newBarrierStore()
	store.hasBarrier = false
	store.poolTargets = []alloc.PoolClearanceTarget{
		{Order: "o1", Node: barrierHostName, Generation: 4}, {Order: "o2", Node: "not-connected"},
	}
	p, reg := barrierPlane(t, store)

	p.scheduleClearanceAsks(t.Context())
	answerPoolAsk(t, p, barrierHostName, "pool-release-o1", nil)
	p.poolAsks.Wait()

	observed := store.poolObservations()
	if len(observed) != 1 {
		t.Fatalf("want one clearance answer recorded, got %+v", observed)
	}
	if obs := observed[0]; obs.Order != "o1" || obs.Node != barrierHostName || !obs.Empty || obs.Running ||
		obs.Fence.Epoch != reg.current() || obs.Fence.Dispatch != 9 || obs.Generation != 4 || obs.AskedAt.IsZero() {
		t.Fatalf("the answer was recorded as %+v, want o1's empty answer under the fence read before it", obs)
	}
	if got := store.observations(); len(got) != 0 {
		t.Fatalf("a release's answer was recorded against the deployment's barrier: %+v", got)
	}

	p.scheduleClearanceAsks(t.Context())
	p.poolAsks.Wait()
	if got := p.QueuedForTest(barrierHostName); got != 0 {
		t.Fatalf("a schedule inside the round asked again: %d queued", got)
	}

	agePoolAsk(p, "o1")
	p.scheduleClearanceAsks(t.Context())
	answerPoolAsk(t, p, barrierHostName, "pool-release-o1", []string{"l1"})
	p.poolAsks.Wait()

	if observed := store.poolObservations(); len(observed) != 2 || observed[1].Empty || !observed[1].Running {
		t.Fatalf("a node listing an instance was recorded as %+v", observed)
	}
}

// A NODE SLOW TO ANSWER HOLDS UP ONLY ITS OWN RELEASE: while its ask is still out,
// another release's node is asked, answers, and is asked again a round later; the slow
// node is not asked a second time beside the first.
func TestASlowPoolNodeHoldsUpOnlyItsOwnRelease(t *testing.T) {
	t.Parallel()

	store := newBarrierStore()
	store.hasBarrier = false
	store.poolRecorded = make(chan alloc.PoolClearanceObservation, 4)
	p, reg := barrierPlane(t, store)
	register(t, p, "fast", config.ProviderDocker)
	store.setFence("fast", alloc.NodeFence{
		Epoch: reg.current(), Dispatch: 1, WireVersion: nodeapi.VersionComputeBarrier, Live: true,
	})
	store.poolTargets = []alloc.PoolClearanceTarget{
		{Order: "slow", Node: barrierHostName}, {Order: "quick", Node: "fast"},
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer func() {
		cancel()
		p.poolAsks.Wait()
	}()

	quick := func(round int) {
		t.Helper()
		answerPoolAsk(t, p, "fast", "pool-release-quick", nil)
		select {
		case obs := <-store.poolRecorded:
			if obs.Order != "quick" || !obs.Empty {
				t.Fatalf("round %d recorded %+v, want the quick node's empty answer", round, obs)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("round %d: the quick node's answer waited on the slow one", round)
		}
	}

	p.scheduleClearanceAsks(ctx)
	quick(1)
	untilPoolAskDone(t, p, "quick")

	// THE SLOW NODE'S FIRST QUESTION IS OUT, queued and never taken, before anything is
	// asked of it again.
	for deadline := time.Now().Add(10 * time.Second); p.QueuedForTest(barrierHostName) != 1; {
		if time.Now().After(deadline) {
			t.Fatal("the slow node's first question was never queued")
		}

		time.Sleep(time.Millisecond)
	}

	agePoolAsk(p, "slow")
	agePoolAsk(p, "quick")
	p.poolMu.Lock()
	aged := p.poolAskedAt["slow"]
	p.poolMu.Unlock()

	p.scheduleClearanceAsks(ctx)

	// THE CLAIM IS TAKEN BEFORE THE SCHEDULE RETURNS, so a second ask of the slow node,
	// had one been started, would already have moved when it was last asked.
	p.poolMu.Lock()
	again := p.poolAskedAt["slow"]
	p.poolMu.Unlock()

	if !again.Equal(aged) {
		t.Fatal("the slow node was asked again while its first question was still out")
	}

	quick(2)
}

// A NODE WHOSE WIRE HAS NO INVENTORY IS NOT ASKED FOR ITS RELEASE, as it is not for the
// deployment's barrier: the command would hold its one slot until it timed out.
func TestAPoolNodeBelowTheBarrierProtocolIsNotAsked(t *testing.T) {
	t.Parallel()

	store := newBarrierStore()
	store.hasBarrier = false
	store.poolTargets = []alloc.PoolClearanceTarget{{Order: "o1", Node: "old"}}
	p := testPlane(t, WithRegistrar(&countingRegistrar{}), WithBarrierStore(store))

	if _, err := p.Register(t.Context(), nodeapi.RegisterRequest{
		MinVersion: nodeapi.MinVersion,
		Version:    nodeapi.VersionComputeBarrier - 1,
		Node:       "old", Provider: config.ProviderDocker, Deployment: deployment,
		VCPU: 8, Memory: 32 * config.GiB,
	}); err != nil {
		t.Fatalf("register an older node: %v", err)
	}
	store.setFence("old", alloc.NodeFence{Epoch: 1, Dispatch: 1, WireVersion: nodeapi.VersionComputeBarrier - 1})

	p.scheduleClearanceAsks(t.Context())
	p.poolAsks.Wait()

	if got := p.QueuedForTest("old"); got != 0 {
		t.Fatalf("an older node was handed %d command(s)", got)
	}
	if got := store.poolObservations(); len(got) != 0 {
		t.Fatalf("an older node's release recorded %+v", got)
	}
}

// THE POOL'S CLEARANCES RUN ON A LOOP OF THEIR OWN: with the deployment's barrier waiting
// on a node that has taken its question and never answers, a release's node is asked,
// and asked again a round later, while that question is still out.
func TestAPoolReleaseIsAskedWhileTheDeploymentsBarrierWaits(t *testing.T) {
	t.Parallel()

	store := newBarrierStore()
	p, reg := barrierPlane(t, store)
	register(t, p, "fast", config.ProviderDocker)
	store.setFence("fast", alloc.NodeFence{
		Epoch: reg.current(), Dispatch: 1, WireVersion: nodeapi.VersionComputeBarrier, Live: true,
	})
	store.poolTargets = []alloc.PoolClearanceTarget{{Order: "quick", Node: "fast"}}
	p.barrierPace = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(t.Context())
	looped := make(chan struct{})

	go func() {
		defer close(looped)

		p.BarrierLoop(ctx)
	}()
	defer func() {
		cancel()
		<-looped
	}()

	// THE BARRIER'S QUESTION TO barrierHostName IS TAKEN AND NEVER ANSWERED, so its pass
	// is waiting from here on.
	if cmd, took, err := p.Poll(ctx, barrierHostName, ""); err != nil || !took || cmd.BarrierID != barrierFixtureID {
		t.Fatalf("the deployment's barrier did not ask %s: %+v, %v, %v", barrierHostName, cmd, took, err)
	}

	asked := 0

	for asked < 2 {
		cmd, took, err := p.Poll(ctx, "fast", "")
		if err != nil || !took {
			t.Fatalf("the fast node was not asked: took %v, %v", took, err)
		}
		if err := p.Result("fast", "", nodeapi.CommandResult{ID: cmd.ID, OK: true, BarrierID: cmd.BarrierID}); err != nil {
			t.Fatalf("Result: %v", err)
		}
		if cmd.BarrierID != "pool-release-quick" {
			continue
		}

		asked++
		untilPoolAskDone(t, p, "quick")
		agePoolAsk(p, "quick")
	}

	if got := p.QueuedForTest(barrierHostName); got != 0 {
		t.Fatalf("the barrier's question to %s was answered or re-sent: %d queued", barrierHostName, got)
	}
}

// THE LONGEST UNASKED IS ASKED FIRST: with every slot's worth of orders due again, an
// order never asked takes a slot ahead of them, so orders whose nodes keep failing
// slowly cannot starve another release.
func TestANeverAskedReleaseIsAskedAheadOfDueOnes(t *testing.T) {
	t.Parallel()

	store := newBarrierStore()
	store.hasBarrier = false
	p, reg := barrierPlane(t, store)

	var targets []alloc.PoolClearanceTarget

	for i := range barrierFanOut + 1 {
		name := fmt.Sprintf("n%d", i)
		register(t, p, name, config.ProviderDocker)
		store.setFence(name, alloc.NodeFence{
			Epoch: reg.current(), Dispatch: 1, WireVersion: nodeapi.VersionComputeBarrier, Live: true,
		})
		targets = append(targets, alloc.PoolClearanceTarget{Order: fmt.Sprintf("o%d", i), Node: name})
	}
	store.poolTargets = targets

	p.poolMu.Lock()
	p.poolAskedAt, p.poolInFlight = map[string]time.Time{}, map[string]bool{}
	for _, target := range targets[:barrierFanOut] {
		p.poolAskedAt[target.Order] = time.Now().Add(-2 * barrierRound)
	}
	p.poolMu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	defer func() {
		cancel()
		p.poolAsks.Wait()
	}()

	p.scheduleClearanceAsks(ctx)

	// THE CLAIM, which the schedule takes before it returns; the ask itself is dispatched
	// by its own goroutine after.
	last := targets[barrierFanOut].Order
	p.poolMu.Lock()
	claimed, out := p.poolInFlight[last], len(p.poolInFlight)
	p.poolMu.Unlock()

	if !claimed || out != barrierFanOut {
		t.Fatalf("the order never asked was not asked first: %s claimed %v, %d asks out", last, claimed, out)
	}
}

// A CORDONED HOST IS ASKED WHAT IT RUNS, UNDER ITS OWN ID (#1673): the clearance loop asks
// each cordoned host a drain waits on, beside the pool's releases and never under one of
// their ids, and records the answer under the cordon it was listed under, against the fence
// read before the question. A host not connected is not asked.
func TestACordonedHostIsAskedWhatItRunsUnderItsOwnID(t *testing.T) {
	t.Parallel()

	store := newBarrierStore()
	store.hasBarrier = false
	store.poolTargets = []alloc.PoolClearanceTarget{{Order: "o1", Node: "not-connected"}}
	store.cordonTargets = []alloc.CordonClearanceTarget{
		{Node: barrierHostName, CordonedAt: "2026-12-09T08:00:00Z"}, {Node: "not-connected", CordonedAt: "x"},
	}
	p, reg := barrierPlane(t, store)

	p.scheduleClearanceAsks(t.Context())
	answerPoolAsk(t, p, barrierHostName, "cordon-"+barrierHostName, nil)
	p.poolAsks.Wait()

	store.mu.Lock()
	observed := slices.Clone(store.cordonObserved)
	store.mu.Unlock()

	if len(observed) != 1 {
		t.Fatalf("want one cordon clearance answer recorded, got %+v", observed)
	}
	if obs := observed[0]; obs.Node != barrierHostName || obs.CordonedAt != "2026-12-09T08:00:00Z" || !obs.Empty ||
		obs.Running || obs.Fence.Epoch != reg.current() || obs.Fence.Dispatch != 9 || obs.AskedAt.IsZero() {
		t.Fatalf("the answer was recorded as %+v, want the cordon's empty answer under the fence read before it", obs)
	}
	if got := store.poolObservations(); len(got) != 0 {
		t.Fatalf("a cordoned host's answer was recorded against a pool release: %+v", got)
	}

	p.poolMu.Lock()
	_, askedAbsent := p.poolAskedAt["cordon-not-connected"]
	p.poolMu.Unlock()

	if askedAbsent {
		t.Fatal("a cordoned host not connected was claimed for an ask")
	}

	// INSIDE THE ROUND IT IS NOT ASKED AGAIN, and after it, a host listing compute is
	// recorded as running.
	p.scheduleClearanceAsks(t.Context())
	p.poolAsks.Wait()
	if got := p.QueuedForTest(barrierHostName); got != 0 {
		t.Fatalf("a schedule inside the round asked again: %d queued", got)
	}

	agePoolAsk(p, "cordon-"+barrierHostName)
	p.scheduleClearanceAsks(t.Context())
	answerPoolAsk(t, p, barrierHostName, "cordon-"+barrierHostName, []string{"l1"})
	p.poolAsks.Wait()

	store.mu.Lock()
	observed = slices.Clone(store.cordonObserved)
	store.mu.Unlock()

	if len(observed) != 2 || observed[1].Empty || !observed[1].Running {
		t.Fatalf("a cordoned host listing an instance was recorded as %+v", observed)
	}
}

// A ROUND THAT COULD NOT READ EITHER LIST FORGETS NOTHING (#1673): a key no list names is
// forgotten only once both were read, so a failed read never makes a host due again early.
func TestAClearanceRoundThatCouldNotReadAListForgetsNothing(t *testing.T) {
	t.Parallel()

	store := newBarrierStore()
	store.hasBarrier = false
	store.poolTargets = []alloc.PoolClearanceTarget{{Order: "o1", Node: barrierHostName}}
	p, _ := barrierPlane(t, store)

	p.scheduleClearanceAsks(t.Context())
	answerPoolAsk(t, p, barrierHostName, "pool-release-o1", nil)
	p.poolAsks.Wait()
	untilPoolAskDone(t, p, "o1")

	asked := func() bool {
		p.poolMu.Lock()
		defer p.poolMu.Unlock()

		_, ok := p.poolAskedAt["o1"]

		return ok
	}
	if !asked() {
		t.Fatal("the order's ask was not counted, so this proves nothing")
	}

	store.mu.Lock()
	store.poolTargets = nil
	store.cordonErr = errors.New("the ledger is away")
	store.mu.Unlock()

	p.scheduleClearanceAsks(t.Context())
	if !asked() {
		t.Error("a round that could not read the cordons' list forgot the order's ask")
	}

	store.mu.Lock()
	store.cordonErr = nil
	store.mu.Unlock()

	p.scheduleClearanceAsks(t.Context())
	if asked() {
		t.Error("a round that read both lists kept the ask of an order neither names")
	}
}

// AN ANSWER LISTING COMPUTE WHOSE RECORD FAILED IS NEVER RUN PAST (#1828): the next answer, though
// empty, is recorded as not empty, ending the run that answer should have ended, and only the one
// after it extends a run again; for a pool release's clearance and a cordoned host's alike.
func TestAnUnrecordedAnswerListingComputeEndsItsRunFirst(t *testing.T) {
	t.Parallel()

	for name, kind := range map[string]struct {
		key, askID string
		target     func(s *barrierStore)
		observed   func(s *barrierStore) []bool
	}{
		"a pool release": {key: "o1", askID: "pool-release-o1",
			target: func(s *barrierStore) {
				s.poolTargets = []alloc.PoolClearanceTarget{{Order: "o1", Node: barrierHostName}}
			},
			observed: func(s *barrierStore) []bool {
				var out []bool
				for _, o := range s.poolObservations() {
					out = append(out, o.Empty)
				}

				return out
			}},
		"a cordoned host": {key: "cordon-" + barrierHostName, askID: "cordon-" + barrierHostName,
			target: func(s *barrierStore) {
				s.cordonTargets = []alloc.CordonClearanceTarget{{Node: barrierHostName}}
			},
			observed: func(s *barrierStore) []bool {
				s.mu.Lock()
				defer s.mu.Unlock()

				var out []bool
				for _, o := range s.cordonObserved {
					out = append(out, o.Empty)
				}

				return out
			}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store := newBarrierStore()
			store.hasBarrier = false
			kind.target(store)
			p, _ := barrierPlane(t, store)

			asked := false
			ask := func(instances []string) {
				t.Helper()

				if asked {
					agePoolAsk(p, kind.key)
				}

				asked = true

				p.scheduleClearanceAsks(t.Context())
				answerPoolAsk(t, p, barrierHostName, kind.askID, instances)
				p.poolAsks.Wait()
			}

			// COMPUTE LISTED, ITS RECORD FAILED.
			store.mu.Lock()
			store.recordFails = 1
			store.mu.Unlock()

			ask([]string{"l1"})

			// A ROUND IN WHICH IT WAITS BUT IS NOT DUE KEEPS ITS MARK: a waiting key's mark is never
			// forgotten.
			p.scheduleClearanceAsks(t.Context())
			p.poolAsks.Wait()

			// THE NEXT ANSWER, EMPTY, ENDS THE RUN; THE ONE AFTER IT EXTENDS ONE AGAIN.
			ask(nil)
			ask(nil)

			if got := kind.observed(store); !slices.Equal(got, []bool{false, false, true}) {
				t.Errorf("the answers were recorded empty %v, want [false false true]: the answer after an "+
					"unrecorded listing of compute ends its run before any extends it", got)
			}

			// AN EMPTY ANSWER WHOSE RECORD FAILED MARKS NOTHING: it could only have extended a run.
			store.mu.Lock()
			store.recordFails = 1
			store.mu.Unlock()

			ask(nil)
			ask(nil)

			if got := kind.observed(store); !slices.Equal(got, []bool{false, false, true, true, true}) {
				t.Errorf("after an empty answer's failed record the answers were recorded empty %v, want both "+
					"empty", got)
			}
		})
	}
}
