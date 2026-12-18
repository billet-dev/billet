package nodeplane

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// barrierRound is how often an outstanding barrier asks the fleet again.
//
// WELL UNDER alloc's absence grace, because what is being established is a
// CONTINUOUS run rather than a single answer. At thirty seconds a five-minute
// window is ten samples, so a host that goes non-empty at any point in it is
// noticed rather than sampled around.
//
// The cost of asking is one command on a node that is by definition idle — the
// barrier only runs once the ledger holds nothing — and the cost of asking too
// rarely is a proof that says less than it appears to.
const barrierRound = 30 * time.Second

// barrierIdle is how long the loop waits when there is nothing to prove.
const barrierIdle = 5 * time.Second

// barrierFanOut bounds how many hosts are asked at once.
//
// AGAINST THE SERVER'S CONCURRENCY, NOT THE CLIENT'S PATIENCE. A node executes
// one command at a time and each command's timeout starts when it is QUEUED, so
// a fleet-wide fan-out starts one clock per host against queues that serve them
// in turn. This is the same lesson the listener's teardown learned; the number
// is small because a barrier is never urgent.
const barrierFanOut = 8

// BarrierStore is the durable half of a compute barrier.
//
// SEPARATE FROM Registrar because it is asked on a timer rather than on the
// command path, and because a plane without one simply never proves anything —
// which is the correct behaviour for the in-process and test wirings, not a
// degraded one.
type BarrierStore interface {
	// ComputeBarrierInForce reports the durable request, if a waiter made one.
	ComputeBarrierInForce(ctx context.Context) (alloc.ComputeBarrier, bool, error)
	// DropComputeBarrier removes a request that can no longer mean anything.
	DropComputeBarrier(ctx context.Context, id string) error
	// AdmissionGeneration is what the barrier's own generation is compared
	// against, so a resume voids it, and whether the deployment is sealed at it.
	AdmissionGeneration(ctx context.Context) (int64, bool, error)
	// Quiescence is the LEDGER barrier. The compute barrier only means something
	// once this holds nothing: until then a legitimate in-flight launch moves a
	// host's dispatch fence on every round and no run can ever complete.
	Quiescence(ctx context.Context) (alloc.Quiescence, error)
	// NodeFenceOf reads the epoch and dispatch generation an observation must be
	// taken against, captured BEFORE the host is asked.
	NodeFenceOf(ctx context.Context, node string) (alloc.NodeFence, bool, error)
	// RecordBarrierObservation stores one fenced answer, or ends that host's run.
	RecordBarrierObservation(ctx context.Context, obs alloc.BarrierObservation) error
	// InvalidateBarrierRun discards whatever a host had proved, because a new
	// incarnation is arriving and the ledger cannot see that yet.
	InvalidateBarrierRun(ctx context.Context, node string) error
	// InvalidateEveryBarrierRun does the same for an arrival that names no host
	// billet can identify — a loopback registration whose body would not decode.
	InvalidateEveryBarrierRun(ctx context.Context) error
	// ResolveQuarantineFor is reused rather than reimplemented: a barrier's
	// inventory is a real inventory, and feeding it through the one path that
	// already fences one frees quarantined capacity while the drain waits.
	ResolveQuarantineFor(ctx context.Context, node string, running []string, epoch int64,
		listed time.Time) (int, error)
	// InventoryMark is now on the clock ResolveQuarantineFor judges a list's date against, the
	// ledger's, which dates a barrier's ask (#1163).
	InventoryMark() time.Time
	// PoolClearanceTargets lists the nodes pool releases wait on (ADR-030): each out of
	// placement, its release asked for, and nothing in the ledger holding it.
	PoolClearanceTargets(ctx context.Context) ([]alloc.PoolClearanceTarget, error)
	// RecordPoolClearance stores one fenced answer to a release's clearance, or ends
	// its run.
	RecordPoolClearance(ctx context.Context, obs alloc.PoolClearanceObservation) error
	// CordonClearanceTargets lists the cordoned hosts a drain of one host waits on
	// (#1673): each in contact and held by nothing in the ledger.
	CordonClearanceTargets(ctx context.Context) ([]alloc.CordonClearanceTarget, error)
	// RecordCordonClearance stores one fenced answer to a cordoned host's clearance, or
	// ends its run.
	RecordCordonClearance(ctx context.Context, obs alloc.CordonClearanceObservation) error
}

// WithBarrierStore lets this plane answer a compute barrier.
func WithBarrierStore(s BarrierStore) Option { return func(p *Plane) { p.barriers = s } }

// WithBarrierPace makes BarrierLoop wait d before its first round and between
// rounds, whatever a round found, in place of its own pacing. For billet's harnesses, whose barrier
// scenarios drive the rounds themselves on a steered clock: a loop asking the
// fleet beside them records answers between theirs. A deployment never sets it.
func WithBarrierPace(d time.Duration) Option { return func(p *Plane) { p.barrierPace = d } }

// BarrierLoop asks the fleet what it is running, for as long as somebody is
// waiting for an answer.
//
// A TIMER FOR THE SAME REASON Watch IS ONE. `billet drain` runs in a separate
// process with no handle to this plane, so its request is a durable row and this
// is what observes it. Nothing else would: an idle sealed deployment dispatches
// no commands at all, which is exactly the state a drain is waiting out.
//
// IT PROVES NOTHING BY ITSELF. Every answer is recorded against a fence captured
// before the question was asked, and the predicate that reads those records is
// alloc's. This loop only makes sure the question keeps being asked.
func (p *Plane) BarrierLoop(ctx context.Context) {
	if p.barriers == nil {
		return
	}

	// THE POOL'S CLEARANCES ON A LOOP OF THEIR OWN, so a deployment barrier waiting on a
	// slow node never delays a release, and joined before this returns, as every loop's
	// goroutines are.
	var pool sync.WaitGroup

	pool.Add(1)

	go func() {
		defer pool.Done()

		p.poolClearanceLoop(ctx)
	}()

	defer pool.Wait()

	// A STEERED PACE COMES BEFORE THE FIRST ROUND TOO, or the round the loop
	// starts with could land among a harness's own.
	wait := p.barrierPace

	for {
		if wait > 0 {
			timer := time.NewTimer(wait)

			select {
			case <-ctx.Done():
				timer.Stop()

				return
			case <-timer.C:
			}
		}

		wait = p.barrierPass(ctx)
		if p.barrierPace > 0 {
			wait = p.barrierPace
		}
	}
}

// barrierPass runs one round of the deployment's barrier, if a drain waits on one, and
// reports how long to wait before the next.
func (p *Plane) barrierPass(ctx context.Context) time.Duration {
	barrier, found, err := p.barriers.ComputeBarrierInForce(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return barrierIdle
		}

		p.log.Warn("could not read whether anybody is waiting for the fleet to be proved idle",
			"error", err)

		return barrierIdle
	}

	if !found {
		return barrierIdle
	}

	// SELF-CLEANING ON A RESUME. The barrier is scoped to the admission
	// generation it was requested under; once somebody reopens admission the
	// fleet may take work again, so every run under it describes a fleet that no
	// longer exists. Dropping the request is what stops this loop asking forever
	// after a drain was abandoned.
	generation, sealed, err := p.barriers.AdmissionGeneration(ctx)
	if err != nil {
		if ctx.Err() == nil {
			p.log.Warn("could not read admission while proving the fleet idle", "error", err)
		}

		return barrierIdle
	}

	if generation != barrier.Generation || !sealed {
		if err := p.barriers.DropComputeBarrier(ctx, barrier.ID); err != nil && ctx.Err() == nil {
			p.log.Warn("could not drop a compute barrier whose admission generation moved",
				"barrier", barrier.ID, "error", err)
		}

		return barrierIdle
	}

	// THE LEDGER FIRST. While a lease is still open a launch may legitimately be
	// dispatched, which moves a host's fence and discards its run — so asking
	// before the ledger is quiet burns commands to produce answers that can never
	// add up. Waiting here is also what makes the two barriers ORDERED rather
	// than merely both true at some point.
	q, err := p.barriers.Quiescence(ctx)
	if err != nil {
		if ctx.Err() == nil {
			p.log.Warn("could not read what the ledger still holds while proving the fleet idle",
				"error", err)
		}

		return barrierIdle
	}

	if !q.Quiet() {
		return barrierIdle
	}

	p.askFleet(ctx, barrier.ID)

	return barrierRound
}

// askFleet puts one inventory command to every host that can answer.
func (p *Plane) askFleet(ctx context.Context, barrierID string) {
	targets := p.barrierTargets()
	if len(targets) == 0 {
		return
	}

	var (
		wg   sync.WaitGroup
		slot = make(chan struct{}, barrierFanOut)
	)

	for _, n := range targets {
		wg.Add(1)

		go func() {
			defer wg.Done()

			select {
			case slot <- struct{}{}:
			case <-ctx.Done():
				return
			}

			defer func() { <-slot }()

			p.askNode(ctx, n, barrierID)
		}()
	}

	wg.Wait()

	// A MARK OUTLIVES NOTHING IT GUARDS: a host this round did not target is out of the fleet, and
	// returns only by a registration, which ends its run.
	asked := make(map[string]bool, len(targets))
	for _, n := range targets {
		asked[n.name] = true
	}

	p.barrierMu.Lock()
	for name := range p.barrierEndFirst {
		if !asked[name] {
			delete(p.barrierEndFirst, name)
		}
	}
	p.barrierMu.Unlock()
}

// barrierTargets lists the live hosts whose wire can answer an inventory.
//
// A HOST BELOW THE BARRIER VERSION IS SKIPPED HERE AND BLOCKS IN THE LEDGER.
// Sending it the command would burn its single command slot for the full
// command timeout on every round, and the answer would be a refusal — which is
// not an inventory. alloc reports it as too old to be asked, which is the fact
// an operator can act on.
func (p *Plane) barrierTargets() []*node {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.expireStaleLocked()

	out := make([]*node, 0, len(p.nodes))

	for _, n := range p.nodes {
		if !answersInventory(n) {
			continue
		}

		out = append(out, n)
	}

	return out
}

// answersInventory says a host's wire has the inventory command. A wire of zero is a
// registration this build did not negotiate — an in-process or test wiring — and is asked,
// because it is this build.
func answersInventory(n *node) bool {
	return n.wireVersion == 0 || n.wireVersion >= nodeapi.VersionComputeBarrier
}

// askNode asks one host what it is running and records the answer against the
// fence it had before the question was sent.
//
// THE FENCE IS CAPTURED FIRST, AND THAT ORDER IS THE PROOF. A launch dispatched
// after this read has already advanced the host's dispatch generation, so the
// recording transaction finds a different number and discards the run — the
// answer is refused rather than an invalidation racing it.
//
// Over-invalidating is possible and harmless: a launch that lands between the
// capture and the queueing costs this round.
func (p *Plane) askNode(ctx context.Context, n *node, barrierID string) {
	fence, listed, asked := p.inventoryOf(ctx, n, barrierID)
	if !asked {
		return
	}

	// AN ANSWER THAT WAS NOT EMPTY WHOSE RECORD FAILED ENDS ITS RUN FIRST (#1830): the next answer,
	// whatever it says, is recorded as not empty, so no later empty one extends the host's run past
	// compute it listed. Kept until such an answer's record commits.
	p.barrierMu.Lock()
	endFirst := p.barrierEndFirst[n.name]
	p.barrierMu.Unlock()

	obs := alloc.BarrierObservation{
		Node: n.name, BarrierID: barrierID, Fence: fence,
		Empty: listed == listedNothing && !endFirst, Running: listed == listedCompute,
	}

	err := p.barriers.RecordBarrierObservation(ctx, obs)

	if !obs.Empty {
		p.barrierMu.Lock()

		if p.barrierEndFirst == nil {
			p.barrierEndFirst = map[string]bool{}
		}

		if err != nil {
			p.barrierEndFirst[n.name] = true
		} else {
			delete(p.barrierEndFirst, n.name)
		}

		p.barrierMu.Unlock()
	}

	if err != nil && ctx.Err() == nil {
		p.log.Warn("could not record what a host said it is running",
			"node", n.name, "error", err)
	}
}

// poolClearanceLoop asks the nodes pool releases wait on what they run (ADR-030), and
// the hosts an operator cordoned (#1673), with no seal, so a host leaving the pool or
// drained alone proves itself idle while the deployment keeps working. It returns once
// ctx is done and every ask it started has.
func (p *Plane) poolClearanceLoop(ctx context.Context) {
	defer p.poolAsks.Wait()

	wait := p.barrierPace

	for {
		if wait > 0 {
			timer := time.NewTimer(wait)

			select {
			case <-ctx.Done():
				timer.Stop()

				return
			case <-timer.C:
			}
		}

		p.scheduleClearanceAsks(ctx)

		wait = barrierIdle
		if p.barrierPace > 0 {
			wait = p.barrierPace
		}
	}
}

// clearanceAsk is one host a round may ask what it runs: under key, which its claim and its
// last ask are counted by, for a pool release or a cordon.
type clearanceAsk struct {
	key  string
	node string
	ask  func(ctx context.Context, n *node)
}

// scheduleClearanceAsks starts the asks of one round, of pool releases' nodes and of
// cordoned hosts, as one list: each due (not asked within barrierRound, no ask of it still
// out) while fewer than barrierFanOut are out in all, THE LONGEST UNASKED FIRST, never
// asked before all, so neither kind's slow hosts take every slot round after round while
// the other's wait. Each runs on its own, so one host slow to answer holds up only its own
// release or drain. What it knew of a key nothing waits on is forgotten only once both
// lists were read.
func (p *Plane) scheduleClearanceAsks(ctx context.Context) {
	asks, read := p.clearanceAsks(ctx)

	p.poolMu.Lock()
	asked := maps.Clone(p.poolAskedAt)
	p.poolMu.Unlock()
	slices.SortStableFunc(asks, func(x, y clearanceAsk) int { return asked[x.key].Compare(asked[y.key]) })

	waiting := make(map[string]bool, len(asks))

	for _, a := range asks {
		waiting[a.key] = true

		n := p.poolClearanceNode(a.node)
		if n == nil || !p.claimPoolAsk(a.key, time.Now()) {
			continue
		}

		p.poolAsks.Add(1)

		go func() {
			defer p.poolAsks.Done()
			defer p.finishPoolAsk(a.key)

			a.ask(ctx, n)
		}()
	}

	if read {
		p.forgetPoolAsks(waiting)
	}
}

// clearanceAsks lists the hosts a round may ask, pool releases' and cordons', and whether
// both lists were read.
func (p *Plane) clearanceAsks(ctx context.Context) ([]clearanceAsk, bool) {
	read := true

	pool, err := p.barriers.PoolClearanceTargets(ctx)
	if err != nil {
		read = false

		if ctx.Err() == nil {
			p.log.Warn("could not read which pool releases wait on their nodes", "error", err)
		}
	}

	cordons, err := p.barriers.CordonClearanceTargets(ctx)
	if err != nil {
		read = false

		if ctx.Err() == nil {
			p.log.Warn("could not read which cordoned hosts a drain waits on", "error", err)
		}
	}

	asks := make([]clearanceAsk, 0, len(pool)+len(cordons))

	for _, target := range pool {
		asks = append(asks, clearanceAsk{key: target.Order, node: target.Node, ask: func(ctx context.Context, n *node) {
			p.askPoolClearance(ctx, n, target)
		}})
	}

	for _, target := range cordons {
		asks = append(asks, clearanceAsk{key: cordonClearanceID(target.Node), node: target.Node,
			ask: func(ctx context.Context, n *node) { p.askCordonClearance(ctx, n, target) }})
	}

	return asks, read
}

// askCordonClearance asks one cordoned host what it runs and records the answer.
func (p *Plane) askCordonClearance(ctx context.Context, n *node, target alloc.CordonClearanceTarget) {
	// THE TIME THE QUESTION IS PUT, before it is dispatched, is what the run is measured
	// by, as a pool release's.
	askedAt := time.Now()

	fence, listed, asked := p.inventoryOf(ctx, n, cordonClearanceID(target.Node))
	if !asked {
		return
	}

	key := cordonClearanceID(target.Node)
	obs := alloc.CordonClearanceObservation{
		Node: target.Node, CordonedAt: target.CordonedAt, Fence: fence,
		Empty: listed == listedNothing && !p.clearanceEndFirst(key), Running: listed == listedCompute,
		AskedAt: askedAt,
	}

	err := p.barriers.RecordCordonClearance(ctx, obs)
	p.clearanceRecorded(key, obs.Empty, err)

	if err != nil && ctx.Err() == nil {
		p.log.Warn("could not record what a cordoned host said it is running",
			"node", target.Node, "error", err)
	}
}

// clearanceEndFirst says whether key's last answer that was not empty went unrecorded, so its
// next answer, whatever it says, ends the run that answer should have ended (#1828).
func (p *Plane) clearanceEndFirst(key string) bool {
	p.poolMu.Lock()
	defer p.poolMu.Unlock()

	return p.poolEndFirst[key]
}

// clearanceRecorded keeps what an answer's record means for key's next one (#1828): a record that
// failed of an answer that was not empty (compute listed, no answer read, or one already ending a
// run) marks the key, since the run it should have ended may still stand, and whether it committed
// cannot be told; one that committed and was not empty lets the mark go, its run ended. An empty
// answer's record, committed or not, changes nothing: it could only have extended a run no mark
// stands against.
func (p *Plane) clearanceRecorded(key string, empty bool, err error) {
	if empty {
		return
	}

	p.poolMu.Lock()
	defer p.poolMu.Unlock()

	if p.poolEndFirst == nil {
		p.poolEndFirst = map[string]bool{}
	}

	if err != nil {
		p.poolEndFirst[key] = true

		return
	}

	delete(p.poolEndFirst, key)
}

// cordonClearanceID is what a cordoned host's inventory asks under, which the node echoes,
// and the key its asks are counted under beside the pool's orders, which never begin so.
func cordonClearanceID(node string) string { return "cordon-" + node }

// claimPoolAsk takes the right to ask order's node now, or says it is not due.
func (p *Plane) claimPoolAsk(order string, now time.Time) bool {
	p.poolMu.Lock()
	defer p.poolMu.Unlock()

	if p.poolAskedAt == nil {
		p.poolAskedAt, p.poolInFlight = map[string]time.Time{}, map[string]bool{}
	}

	if p.poolInFlight[order] || len(p.poolInFlight) >= barrierFanOut {
		return false
	}

	if last, ok := p.poolAskedAt[order]; ok && now.Sub(last) < barrierRound {
		return false
	}

	p.poolInFlight[order], p.poolAskedAt[order] = true, now

	return true
}

func (p *Plane) finishPoolAsk(order string) {
	p.poolMu.Lock()
	defer p.poolMu.Unlock()

	delete(p.poolInFlight, order)
}

// forgetPoolAsks drops what it knew of an order no release waits on any more.
func (p *Plane) forgetPoolAsks(waiting map[string]bool) {
	p.poolMu.Lock()
	defer p.poolMu.Unlock()

	for order := range p.poolAskedAt {
		if !waiting[order] && !p.poolInFlight[order] {
			delete(p.poolAskedAt, order)
		}
	}

	// A MARK OUTLIVES NOTHING IT GUARDS: a release or a cordon no longer waiting has no run.
	for key := range p.poolEndFirst {
		if !waiting[key] && !p.poolInFlight[key] {
			delete(p.poolEndFirst, key)
		}
	}
}

// askPoolClearance asks one release's node what it runs and records the answer.
func (p *Plane) askPoolClearance(ctx context.Context, n *node, target alloc.PoolClearanceTarget) {
	// THE TIME THE QUESTION IS PUT, before it is dispatched, is what the run is measured
	// by: an answer recorded late says nothing about the time it was recorded.
	askedAt := time.Now()

	fence, listed, asked := p.inventoryOf(ctx, n, poolClearanceID(target.Order))
	if !asked {
		return
	}

	// AN ANSWER LISTING COMPUTE WHOSE RECORD FAILED ENDS ITS RUN FIRST (#1828): the next answer,
	// whatever it says, is recorded as not empty, so no later empty one extends a run past it.
	obs := alloc.PoolClearanceObservation{
		Order: target.Order, Node: target.Node, Fence: fence,
		Empty: listed == listedNothing && !p.clearanceEndFirst(target.Order), Running: listed == listedCompute,
		AskedAt: askedAt, Generation: target.Generation,
	}

	err := p.barriers.RecordPoolClearance(ctx, obs)
	p.clearanceRecorded(target.Order, obs.Empty, err)

	if err != nil && ctx.Err() == nil {
		p.log.Warn("could not record what a pool host leaving said it is running",
			"order", target.Order, "node", target.Node, "error", err)
	}
}

// poolClearanceID is what a release's inventory asks under, which the node echoes.
func poolClearanceID(order string) string { return "pool-release-" + order }

// poolClearanceNode is the connected node of that name whose wire can answer an
// inventory, or nil.
func (p *Plane) poolClearanceNode(name string) *node {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.expireStaleLocked()

	n, ok := p.nodes[name]
	if !ok || !answersInventory(n) {
		return nil
	}

	return n
}

// listing is what an inventory answer said: nothing, compute, or no answer at all (a
// host that could not be asked, could not read its provider, or answered another question).
type listing int

const (
	listedNoAnswer listing = iota
	listedNothing
	listedCompute
)

// inventoryOf asks one host what it is running under askID, and reports the fence read
// before the question, what the answer listed, and whether there is anything to record:
// a host the ledger has no fence for has none.
func (p *Plane) inventoryOf(ctx context.Context, n *node, barrierID string) (alloc.NodeFence, listing, bool) {
	fence, found, err := p.barriers.NodeFenceOf(ctx, n.name)
	if err != nil {
		if ctx.Err() == nil {
			p.log.Warn("could not read a host's barrier fence", "node", n.name, "error", err)
		}

		return alloc.NodeFence{}, listedNoAnswer, false
	}

	if !found {
		// In the plane's map and not in the ledger. Nothing can be proved about a
		// host the clearance query will never walk, so there is nothing to record.
		return alloc.NodeFence{}, listedNoAnswer, false
	}

	id, err := commandID()
	if err != nil {
		p.log.Warn("could not mint an inventory command id", "node", n.name, "error", err)

		return alloc.NodeFence{}, listedNoAnswer, false
	}

	// THE LIST IS TAKEN AFTER THIS ASK, at every version: a node lists only once the
	// command reaches it, so the moment it is asked dates what its answer omits (#1163).
	asked := p.barriers.InventoryMark()

	pend := &pending{
		cmd: nodeapi.Command{
			ID: id, Kind: nodeapi.CommandInventory, BarrierID: barrierID,
		},
		done: make(chan nodeapi.CommandResult, 1),
		// FENCED TO THE REGISTRATION THE FENCE ABOVE WAS READ UNDER. dispatch
		// refuses if a registration is in flight or the installed epoch has moved,
		// which is what stops a superseded process answering under its
		// replacement's epoch.
		expectedLedgerEpoch: fence.Epoch,
	}

	res, err := p.dispatch(ctx, n, pend)

	listed := listedNoAnswer

	switch {
	case err != nil:
		// A host that could not be asked has not said it is empty. The run ends.
		if ctx.Err() != nil {
			return alloc.NodeFence{}, listedNoAnswer, false
		}

		p.log.Info("a host did not answer what it is running; its idle run starts again",
			"node", n.name, "error", err)
	case !res.OK:
		p.log.Info("a host could not read its provider; its idle run starts again",
			"node", n.name, "error", res.Error)
	case res.BarrierID != barrierID:
		// AN ECHO THAT DOES NOT MATCH IS NOT AN ANSWER TO THIS QUESTION. Only
		// reachable from a node that is confused or hostile, and the safe reading
		// of both is that this host has said nothing.
		p.log.Warn("a host answered an inventory for a different barrier",
			"node", n.name, "asked", barrierID, "answered", res.BarrierID)
	default:
		listed = listedNothing
		if len(res.Instances) > 0 {
			listed = listedCompute
		}

		// A REAL INVENTORY, SO IT SETTLES REAL CAPACITY. The quarantine resolver
		// is the one path that already fences an inventory against the node epoch,
		// and reusing it means a drain actively converges the quarantined leases it
		// is otherwise waiting on rather than merely watching them.
		if freed, err := p.barriers.ResolveQuarantineFor(
			ctx, n.name, res.Instances, fence.Epoch, asked); err != nil {
			if ctx.Err() == nil {
				p.log.Warn("could not reconcile quarantined capacity from a barrier inventory",
					"node", n.name, "error", err)
			}
		} else if freed > 0 {
			p.log.Info("freed capacity held for compute a host says it is not running",
				"node", n.name, "leases", freed)
		}
	}

	return fence, listed, true
}

// BarrierTargetsForTest names the hosts a barrier round would ask, sorted.
//
// SORTED RATHER THAN IN askFleet's ORDER, which is a map iteration and therefore
// no order at all — an assertion against it would pass or fail by chance.
//
// Exported for tests only, and it exists because the skip it reveals is half of
// one rule: a host below the barrier version must not be SENT the command, and
// must be reported as unprovable. The two halves live in different packages, so
// without this an end-to-end test can only see the second and a mutant that
// deletes the first survives it.
func (p *Plane) BarrierTargetsForTest() []string {
	// barrierTargets takes p.mu itself, so nothing here may read p.nodes: sizing
	// the slice from it would be a read outside the lock.
	targets := p.barrierTargets()

	out := make([]string, 0, len(targets))

	for _, n := range targets {
		out = append(out, n.name)
	}

	slices.Sort(out)

	return out
}

// AskNodeForTest runs one barrier round against one host.
//
// Exported for tests only. The loop's own cadence is minutes wide by design, and
// a test that waited it out would be testing time.NewTimer.
func (p *Plane) AskNodeForTest(ctx context.Context, name, barrierID string) error {
	p.mu.Lock()
	n, ok := p.nodes[name]
	p.mu.Unlock()

	if !ok {
		return fmt.Errorf("%w: %s", ErrUnregistered, name)
	}

	if p.barriers == nil {
		return errors.New("nodeplane: this plane has no barrier store")
	}

	p.askNode(ctx, n, barrierID)

	return nil
}
