package server

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
)

// heartbeatLoop renews this listener's leases until the context ends.
//
// The interval is a fraction of the TTL so a single missed beat — a busy
// database, a slow write — does not expire anything.
func (l *Listener) heartbeatLoop(ctx context.Context) {
	// AN OVERRUN THAT FIRED IS JOINED BEFORE THE LOOP RETURNS, so a report under
	// way as the plane stops reaches whoever it tells before they stop too.
	var overruns sync.WaitGroup
	defer overruns.Wait()

	ticker := time.NewTicker(l.heartbeatInterval())
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// ARMED BEFORE THE PASS AND STOPPED AFTER IT, so an overrun is told
			// while the pass is still stuck, lock wait included, rather than once
			// it has ended and the evidence with it.
			disarm := l.armOverrun(&overruns)

			l.heartbeatPass(ctx)

			disarm()
		}
	}
}

// armOverrun starts the timer that reports this pass as overrun, counting it in
// told until it is either stopped before it fired or has finished telling. It
// returns the disarm, which the loop calls once the pass has ended.
func (l *Listener) armOverrun(told *sync.WaitGroup) func() {
	if l.heartbeatOverrun == nil {
		return func() {}
	}

	told.Add(1)

	timer := time.AfterFunc(l.heartbeatInterval(), func() {
		defer told.Done()

		l.heartbeatOverrun()
	})

	return func() {
		if timer.Stop() {
			told.Done()
		}
	}
}

// heartbeatPass renews everything this listener holds, once.
//
// EACH PASS IS BOUNDED so that the allocator calls made under l.mu cannot run
// on unboundedly. The loop's own context is already detached from Run's caller,
// so cancellation will not end them; what does is this deadline, which the
// allocator's context-aware SQLite operations honour. Without it a slow pass
// holds l.mu, and the teardown blocks on that mutex behind the defer that would
// have stopped the loop.
//
// THE BUDGET STARTS AFTER THE LOCK, AND THAT ORDER IS THE WHOLE POINT. Started
// at the tick, a pass spends its deadline WAITING FOR BILLET'S OWN MUTEX and
// then asks the allocator nothing — after which `renew` reads that silence as
// the allocator's rather than as its own. Past the TTL that is `renewalStale`,
// which drops escrow that is still ours: an ordinary stall, since `assign` holds
// this mutex across allocator writes, manufacturing the conclusion that a lease may
// already have been reaped.
// Bounding the ALLOCATOR CALLS is what the deadline is for, and they do not
// begin until the lock is held.
//
// A function rather than the loop body so both the cancellation and the unlock
// are deferred: a panic in heartbeatHeld would otherwise leave the mutex held.
func (l *Listener) heartbeatPass(ctx context.Context) {
	l.lockForHeartbeat()

	pass, endPass := context.WithTimeout(ctx, l.heartbeatInterval())

	// REGISTERED IN THIS ORDER so they run in the other one: the mutex is
	// released before the pass's timer is stopped, rather than held across it.
	defer endPass()
	defer l.mu.Unlock()

	l.heartbeatHeld(pass)
}

// lockForHeartbeat takes the escrow mutex for one heartbeat pass.
//
// An indirection only so a test can stand exactly at the lock boundary. THE GATE
// DOES NOT REPLACE THE ACQUISITION: production takes l.mu here whether or not a
// gate is installed, so no callback can leave this returning without the mutex,
// take it twice, or release one it does not hold. See the heartbeatLock field
// for why the seam has to be at the lock and not above it.
func (l *Listener) lockForHeartbeat() {
	if l.heartbeatLock != nil {
		l.heartbeatLock()
	}

	l.mu.Lock()
}

// heartbeatInterval is how often held capacity is renewed: a third of the
// allocator's ACTUAL TTL, so two consecutive failures are survivable. Read from the
// ALLOCATOR, because with a shorter configured TTL a cadence derived from the
// default lets every lease expire between beats.
func (l *Listener) heartbeatInterval() time.Duration {
	if ttl := l.alloc.LeaseTTL(); ttl > 0 {
		return ttl / 3
	}

	return alloc.DefaultLeaseTTL / 3
}

// renewal is what a heartbeat established about one lease.
//
// FOUR OUTCOMES, NOT TWO. "Not renewable" would cover two different facts — the
// allocator SAYING the lease is not ours, and the allocator not answering at all
// — and only the first is evidence about who owns the compute.
type renewal int

const (
	// renewalOwned: the allocator confirmed the lease is still this listener's, renewed here
	// or by its node, or it is over by this listener's own release (releaseOut).
	renewalOwned renewal = iota
	// renewalLost: the allocator says it is not — fenced, or gone from the ledger.
	renewalLost
	// renewalUnknown: no answer, and not for long enough to matter yet.
	renewalUnknown
	// renewalStale: no answer for longer than a lease can survive, so the reaper
	// may already have taken it. Not evidence that it is lost, but no longer a
	// reason to advertise it.
	renewalStale
)

// advertisable reports whether a lease with this outcome may still be counted as
// capacity.
func (r renewal) advertisable() bool {
	return r == renewalOwned || r == renewalUnknown
}

// heartbeatHeld renews the leases this listener is advertising, and drops any it has
// lost.
//
// This is what makes the reaper safe to run at all: a lease expires after 90 seconds
// without a heartbeat while a long poll blocks for about 50, so escrow held across
// two polls would be reclaimed underneath a listener still advertising it.
//
// A lease the allocator says is not this listener's is DROPPED rather than retried.
// Silence drops escrow once it has outlasted the TTL, and a running job's lease
// never: its machine runs on whatever the ledger says, and the next answer says whose the
// lease is.
func (l *Listener) heartbeatHeld(ctx context.Context) {
	l.silence.begin()
	defer l.saySilence()

	renew := l.renewAll(ctx)

	kept := l.held[:0]

	for _, lease := range l.held {
		// Escrow only: nothing has been launched against it, so dropping one owes
		// nobody anything. The ledger entry is left to the reaper.
		if renew(lease).advertisable() {
			kept = append(kept, lease)
		} else {
			delete(l.heldOrder, lease.ID)
			l.backingLost++
		}
	}

	l.held = kept

	// A surplus release may wait behind another SQLite writer. It remains owned
	// and counted until Release confirms otherwise, so it needs the same heartbeat
	// protection as ordinary idle escrow while that call is in flight.
	for id, lease := range l.releasing {
		if renew(lease).advertisable() {
			continue
		}

		delete(l.releasing, id)
		delete(l.confirmed, id)
		delete(l.heldOrder, id)
	}

	// RUNNING and ACQUIRING leases are renewed too. They are open in the ledger
	// exactly like held ones, so a lease whose job is in flight — or whose job
	// billet has promised to run — expires just as readily, and its capacity would
	// then be escrowed by another tier while GitHub still believes this scale set
	// has the job.
	for id, lease := range l.running {
		outcome := renew(lease)
		if outcome.advertisable() {
			continue
		}

		// THE LEASE IS LOST AND ITS MACHINE IS LEFT ALONE. A reaper that found the lease
		// expired says nobody renewed it, never that its job is over: the ledger may have
		// been out of reach while the job ran on. So nothing is owed a destroy here. The
		// lease is quarantined, still charged, until its completion settles it or its node
		// says what became of the machine; one whose lease is over altogether is the
		// node's orphan, ended once the plane accepted the list it is in. A destroy a
		// completion already asked for stays where it is.
		if outcome == renewalLost && !l.gone[lease.ID] {
			l.letGo++
		}

		delete(l.running, id)
		delete(l.runningJobs, id)
		delete(l.confirmed, lease.ID)
	}

	for id, p := range l.acquiring {
		// REPORTED, not reclaimed. Billet acquired this job and owes GitHub a
		// runner for it; releasing the escrow on a timer would not hand the work
		// back, because there is no way to hand it back. What it would do is let
		// another tier take the slot and leave the eventual assignment with
		// nothing behind it.
		//
		// So the lease is renewed like any other and the operator is told. The
		// capacity is genuinely still owed; the thing that resolves it is the
		// session ending, which releases every promise with it.
		if !p.reported && time.Since(p.at) > l.stalePromise {
			p.reported = true

			l.log.Warn("an acquired job has gone unassigned for a long time; its escrow is "+
				"still held because billet owes github a runner for it",
				"tier", l.tier, "request", id, "waited", time.Since(p.at).Round(time.Second))
		}

		// NOTHING WAS LAUNCHED for a promise, so unlike a running lease there is no
		// compute to owe anyone. The acquisition billet made to GitHub cannot be
		// honoured without capacity, and no local record makes it honourable.
		if !renew(p.lease).advertisable() {
			delete(l.acquiring, id)
			delete(l.confirmed, p.lease.ID)
			delete(l.heldOrder, p.lease.ID)
			l.backingLost++
		}
	}

	l.pruneConfirmed()
}

// pruneConfirmed drops renewal timestamps for leases this listener no longer
// holds.
//
// REBUILT FROM THE LIVE SETS rather than deleted at each departure. A lease
// leaves by many routes — completion, release, fencing, a reap, a failed launch,
// the shutdown drain — and a delete on each is a list that silently goes stale
// the next time a route is added. This map is bounded by what the listener
// actually holds, which the capacity budget already bounds, so one sweep per
// heartbeat costs nothing and cannot be forgotten.
func (l *Listener) pruneConfirmed() {
	if len(l.confirmed) == 0 {
		return
	}

	live := make(map[string]struct{},
		len(l.held)+len(l.releasing)+len(l.running)+len(l.acquiring))

	for _, lease := range l.held {
		live[lease.ID] = struct{}{}
	}
	for id := range l.releasing {
		live[id] = struct{}{}
	}

	for _, lease := range l.running {
		live[lease.ID] = struct{}{}
	}

	for _, p := range l.acquiring {
		live[p.lease.ID] = struct{}{}
	}

	for id := range l.confirmed {
		if _, ok := live[id]; !ok {
			delete(l.confirmed, id)
		}
	}
}

// renewAll renews every lease this listener holds in one call, and answers
// each lease's renewal when asked for it, once.
//
// ONE CALL FOR THE PASS, because a renewal's cost is its commit, and one
// transaction a lease committed once for every lease the listener holds every
// pass: at the target fleet of ADR-023, 4,096 leases, that held the ledger's
// writer slot half the time on storage whose commit waits for the network
// (docs/reference/records/ledger-write-budget.md). The allocator answers each
// lease exactly as its own renewal would, and one its node renews
// (alloc.ErrNodeRenews) apart.
//
// JUDGED WHERE IT IS ASKED, in the order the pass asks, so the log and the
// confirmations read as they did when each lease was renewed by itself; and
// once, because a lease in two sets is one lease.
func (l *Listener) renewAll(ctx context.Context) func(*alloc.Lease) renewal {
	var (
		leases []*alloc.Lease
		refs   []alloc.LeaseRef
		seen   = map[*alloc.Lease]bool{}
	)

	add := func(lease *alloc.Lease) {
		if !seen[lease] {
			seen[lease] = true
			leases = append(leases, lease)
			refs = append(refs, alloc.LeaseRef{ID: lease.ID, Epoch: lease.Epoch})
		}
	}

	for _, lease := range l.held {
		add(lease)
	}
	for _, lease := range l.releasing {
		add(lease)
	}
	for _, lease := range l.running {
		add(lease)
	}
	for _, p := range l.acquiring {
		add(p.lease)
	}

	// CONFIRMED AS OF WHEN IT WAS ASKED, never as of when the call returned. A
	// lease's expiry is pushed out from when its batch was written, which is no
	// earlier than this; the call returns after its last batch, which can be
	// much later. Confirming at the return would date an early batch's renewal
	// after the expiry it actually wrote, and keep a lease advertised past the
	// moment the reaper may take it.
	asked := time.Now()

	if l.heartbeatRenew != nil {
		l.heartbeatRenew()
	}

	answers := make(map[*alloc.Lease]error, len(leases))
	if len(refs) > 0 {
		for i, err := range l.alloc.HeartbeatMany(ctx, refs) {
			answers[leases[i]] = err
		}
	}

	launched := make(map[*alloc.Lease]bool, len(l.running))
	for _, lease := range l.running {
		// NOT ONE WHOSE NODE SAID NOTHING RUNS, whose failed launch could not be settled: it
		// has no machine to leave alone, and renewing it would hold its room for good.
		launched[lease] = !l.gone[lease.ID]
	}

	judged := make(map[*alloc.Lease]renewal, len(leases))

	return func(lease *alloc.Lease) renewal {
		if r, ok := judged[lease]; ok {
			return r
		}

		// A LEASE NOBODY ASKED ABOUT HAS NO ANSWER, never a renewal: a nil
		// error read from a map that lacks it would confirm a lease no write
		// renewed, and keep it advertised past its expiry.
		err, ok := answers[lease]
		if !ok {
			err = errNotAsked
		}

		r := l.renewed(lease, err, asked, launched[lease])
		judged[lease] = r

		return r
	}
}

// errNotAsked is the answer for a lease a heartbeat pass judges without having
// asked the allocator to renew it, which renewed reads as no answer.
var errNotAsked = errors.New("server: this lease was not in the pass's renewal")

// renewed says what one lease's renewal answer means for this listener, the
// renewal having been asked for at asked. launched is whether a machine may be running
// against it, which silence never takes from this listener.
func (l *Listener) renewed(lease *alloc.Lease, err error, asked time.Time, launched bool) renewal {
	if err == nil {
		l.silence.answered = true

		if launched {
			l.silence.renewed++
		}

		l.confirmed[lease.ID] = asked

		return renewalOwned
	}

	// ITS NODE RENEWS IT, as after the node's process was replaced and the new one took the
	// job over. The job is still this listener's to count and to end; only the renewal is not.
	if errors.Is(err, alloc.ErrNodeRenews) {
		l.silence.answered = true
		l.confirmed[lease.ID] = asked

		return renewalOwned
	}

	// AN ANSWER OUTRANKS A DEADLINE. The allocator can say "this lease is not
	// yours" and have that answer arrive a moment after the pass deadline expired;
	// checking ctx.Err() first would discard it and keep advertising a lease
	// somebody else now holds. A context error explains why there is no answer, so
	// it may only be consulted when there is none.
	//
	// DEFENSIVE, and honestly labelled as such: no test drives it, because with
	// the real allocator a cancelled context fails inside the driver before any
	// query runs, so ErrFenced and a dead context cannot be produced together on
	// demand. The interleaving that reaches it — cancellation landing between a
	// successful query and this check — is real but not schedulable from a test.
	// The ordering costs nothing and the alternative is a known-wrong precedence.
	if errors.Is(err, alloc.ErrFenced) || errors.Is(err, alloc.ErrLeaseNotFound) {
		l.silence.answered = true

		// NOT LOST BUT BEING GIVEN BACK by its own finished job, whose release takes it out of running.
		if l.releaseOut(lease.ID) {
			return renewalOwned
		}

		if launched {
			l.silence.lost++

			l.log.Warn("lost a running job's lease; its machine is left alone, and its completion or its node "+
				"settles what the lease still holds", "tier", l.tier, "lease", lease.ID, "error", err)
		} else {
			l.log.Warn("lost an escrowed lease; no longer advertising it",
				"tier", l.tier, "lease", lease.ID, "error", err)
		}

		delete(l.confirmed, lease.ID)

		return renewalLost
	}

	// NO ANSWER. Shutting down, the pass ran out of its own deadline, or the database
	// is busy — the allocator never said this lease was not ours, so it is kept.
	// Dropping it would remove it from the release path too, and the ledger would keep
	// counting it until the reaper got it back.
	//
	// BUT NOT FOREVER. "No evidence it is lost" stops being a reason once the TTL has
	// passed without a single confirmed renewal: by then the reaper can have taken it,
	// and advertising capacity that is now someone else's is the exact double-admission
	// the escrow exists to prevent.
	//
	// The clock starts when the lease is TRACKED, not when the first renewal fails —
	// otherwise a never-confirmed lease gets an extra TTL it never earned. Every entry
	// point seeds `confirmed`, so a missing entry means the lease is not one of ours to
	// renew.
	last, seen := l.confirmed[lease.ID]
	if !seen {
		l.log.Warn("renewing a lease this listener never recorded; treating it as unknown",
			"tier", l.tier, "lease", lease.ID)

		l.confirmed[lease.ID] = time.Now()
	}

	// A force under way answers, and says no: that is no silence, whatever the lease is and
	// however lately it was renewed.
	if errors.Is(err, alloc.ErrForceRelease) {
		l.silence.answered = true
	}

	if seen && time.Since(last) > l.alloc.LeaseTTL() {
		// SILENCE NEVER GIVES UP A RUNNING JOB'S LEASE. It is asked for again at the next
		// pass, and renewed if nothing reaped it meanwhile.
		if launched {
			if !errors.Is(err, alloc.ErrForceRelease) {
				l.silence.kept(last, err)
			}

			return renewalUnknown
		}

		l.log.Error("could not renew an escrowed lease for longer than its TTL; it is no "+
			"longer being advertised, because the reaper may already have reclaimed it",
			"tier", l.tier, "lease", lease.ID, "since", time.Since(last).Round(time.Second),
			"error", err)

		delete(l.confirmed, lease.ID)

		return renewalStale
	}

	l.log.Warn("could not renew an escrowed lease; keeping it",
		"tier", l.tier, "lease", lease.ID, "error", err)

	return renewalUnknown
}

// ledgerSilence is what one tier's heartbeats say of a ledger that has not renewed its
// running jobs' leases for longer than a lease lasts. Guarded by the listener's mutex.
type ledgerSilence struct {
	// since is the oldest renewal a silence began after, zero while there is none.
	since time.Time

	// How many running jobs' leases the ledger said were lost, since the silence began or in
	// the pass under way: a ledger can come back a batch at a time.
	lost int

	// What the pass under way found: the running jobs kept past their TTL with the oldest
	// renewal among them and why, whether the ledger answered for any lease, and how many
	// running ones it renewed.
	overdue  int
	oldest   time.Time
	err      error
	answered bool
	renewed  int
}

func (s *ledgerSilence) begin() {
	next := ledgerSilence{since: s.since}
	if !s.since.IsZero() {
		next.lost = s.lost
	}

	*s = next
}

func (s *ledgerSilence) kept(last time.Time, err error) {
	s.overdue++

	if s.oldest.IsZero() || last.Before(s.oldest) {
		s.oldest, s.err = last, err
	}
}

// saySilence says once that the ledger has been silent for longer than a running job's
// lease lasts, and once that it is back: without it the jobs run on and nothing says that
// nobody could renew them.
func (l *Listener) saySilence() {
	s := &l.silence

	switch {
	case s.since.IsZero() && s.overdue > 0:
		s.since = s.oldest

		l.timings.ledgerSilent(l.tier)
		l.log.Error("the ledger has not renewed this tier's running jobs for longer than a lease lasts; "+
			"their machines are left running and every lease is asked for again",
			"tier", l.tier, "silent", time.Since(s.since).Round(time.Second), "running", s.overdue, "error", s.err)
	case !s.since.IsZero() && s.answered && s.overdue == 0:
		l.log.Info("the ledger answers again; a lease that expired meanwhile stays charged until its job's "+
			"completion or its node settles it",
			"tier", l.tier, "silent", time.Since(s.since).Round(time.Second), "renewed", s.renewed, "expired", s.lost)

		s.since = time.Time{}
	}
}
