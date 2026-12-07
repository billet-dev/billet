package firecracker

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/lease"
	"github.com/junioryono/billet/internal/provider"
)

// spaceWatcher is a root disk whose guests share a pool that can run out of space
// (internal/thinroot's, ADR-033). A disk without one has nothing to watch.
type spaceWatcher interface {
	// LostWrites answers the root disks whose guests may have lost writes to a full
	// pool, by name: a durable obligation, kept until each disk is discarded.
	LostWrites(ctx context.Context) ([]string, error)
	// StillLost answers whether the root disk name is still marked so, asked again under
	// the lease's lock before its guest is named (#1493).
	StillLost(ctx context.Context, name string) (bool, error)
}

// poolFullPoll is how often a provider whose root disks share a pool asks which
// guests must stop, and poolStopRepeat how long it waits before naming a guest again
// that is still running: a notice the node could not act on (a guest still being
// launched, a failure it could not record) is named again rather than lost.
var (
	poolFullPoll   = 5 * time.Second
	poolStopRepeat = 30 * time.Second
	// stillLostBound bounds the wait for a lease's lock before a guest LostWrites answered
	// is named: a launch or a teardown of it holds the lock, and the next poll asks again.
	stillLostBound = 30 * time.Second
)

// poolStops is when each guest was last named for a stop: a full pool's, or rules that could
// not be put back.
type poolStops struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// listed is what a List beside the owed-end poll answered.
type listed struct {
	instances []*Instance
	err       error
}

// listBeside runs list beside the owed-end poll (#1489): List waits on the host's lifecycle lock, and an
// end owed meanwhile is named at the next poll, never after it. ONE AT A TIME, THE PROVIDER'S, as the
// pool's read is: a List still going when this returns is taken up by the next call, never begun again
// beside it, where it would queue ahead of the stop its notice asks for.
func (p *Provider) listBeside(ctx context.Context, list func(context.Context) ([]*Instance, error),
	endings func() []string,
) ([]*Instance, *provider.InterruptionNotice, error) {
	p.poolMu.Lock()
	answer := p.listing
	if answer == nil {
		answer = make(chan listed, 1)
		p.listing = answer

		go func() {
			instances, err := list(ctx)
			answer <- listed{instances, err}
		}()
	}
	p.poolMu.Unlock()

	for {
		timer := time.NewTimer(poolFullPoll)

		select {
		case <-ctx.Done():
			timer.Stop()

			return nil, nil, ctx.Err()
		case l := <-answer:
			timer.Stop()

			p.poolMu.Lock()
			p.listing = nil
			p.poolMu.Unlock()

			return l.instances, nil, l.err
		case <-timer.C:
			if notice := p.owedEnd(ctx, endings); notice != nil {
				return nil, notice, nil
			}
		}
	}
}

// NextInterruption names each guest the node must stop for a cause of this host's: one whose
// root disk the disk marks as having lost writes to a full pool, with lease.RootPoolFullReason
// (ADR-033), and one whose network allowlist's rules had gone and could not be put back, with
// lease.EgressUnrestoredReason (#1450). The node stops it and records the job disrupted; one
// still running poolStopRepeat after it was named is named again, until it is gone.
//
// A GUEST WHOSE WRITES FAIL MAY STILL REPORT SUCCESS: a guest's writes land in the
// host's page cache first and the failure surfaces in the host's writeback, where
// the guest never sees it, so billet ends every guest that was on the pool rather
// than let a job pass on lost writes. SO MAY A JOB WHOSE LIST WAS NOT IN FORCE, which
// may have reached anything meanwhile. A provider with neither a pool nor an egress
// host never answers: the call waits for ctx.
func (p *Provider) NextInterruption(ctx context.Context) (*provider.InterruptionNotice, error) {
	watcher, watches := p.disk.(spaceWatcher)

	endings := p.endingForStops
	if endings == nil && p.egress != nil {
		endings = p.egress.Ending
	}

	if !watches && endings == nil {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	list := p.listForStops
	if list == nil {
		list = p.List
	}

	for {
		var (
			lost    []string
			poolErr error
		)

		if notice := p.owedEnd(ctx, endings); notice != nil {
			return notice, nil
		}

		// A POOL'S READ RUNS BESIDE THE POLL, ONE AT A TIME, THE PROVIDER'S: it can wait minutes on
		// its lock, and an end owed meanwhile is named at the next poll, never after it; a read still
		// going when this returns is taken up by the next call, never begun again beside it.
		reading := p.poolRead(ctx, watcher, watches)

		timer := time.NewTimer(poolFullPoll)

		select {
		case <-ctx.Done():
			timer.Stop()

			return nil, ctx.Err()
		case r := <-reading:
			timer.Stop()
			p.poolReadDone()

			lost, poolErr = r.lost, r.err
		case <-timer.C:
			continue
		}

		// AN END OWED WHILE IT WAS READ IS NAMED BEFORE ANYTHING IT SAYS.
		if notice := p.owedEnd(ctx, endings); notice != nil {
			return notice, nil
		}

		if len(lost) > 0 {
			instances, notice, err := p.listBeside(ctx, list, endings)
			if notice != nil || err != nil {
				return notice, err
			}

			if notice := p.nextLost(ctx, watcher, instances, lost); notice != nil {
				return notice, nil
			}
		}

		if poolErr != nil {
			return nil, poolErr
		}

		// A POOL READ WITH NOTHING OWED WAITS ITS POLL before the next, as it always has.
		wait := time.NewTimer(poolFullPoll)
		select {
		case <-ctx.Done():
			wait.Stop()

			return nil, ctx.Err()
		case <-wait.C:
		}
	}
}

// nextLost is a notice for the first listed guest owed a stop for a full pool whose root disk
// is still marked once its lease's lock is held (#1493): LostWrites read the marks by name, and
// a launch of the name between that read and the list (a marked volume discarded, its name
// launched again in the store or as a new volume) is a guest that was never on the pool while
// it was full. A guest whose mark could not be read again is named at a later poll, never now.
func (p *Provider) nextLost(ctx context.Context, watcher spaceWatcher, instances []*Instance,
	lost []string,
) *provider.InterruptionNotice {
	names := map[string]string{}
	for _, inst := range instances {
		names[inst.ID] = inst.Name
	}

	remaining := slices.Clone(lost)

	// AT MOST ONE ASK A MARKED NAME: each guest not named leaves the names asked.
	for range lost {
		notice := p.poolStops.next(instances, remaining, nil, time.Now())
		if notice == nil {
			return nil
		}

		// BY THE ROOT DISK'S NAME, which the disk marks and the lease's lock is taken by.
		name := names[notice.InstanceID]

		still, err := p.stillLost(ctx, watcher, name)
		if err == nil && still {
			return notice
		}

		if err != nil {
			p.log.Warn("could not read again whether a guest's root disk lost writes to a full pool; it is named "+
				"at a later poll", "runner", name, "error", err)
		}

		p.poolStops.forget(notice.InstanceID)
		remaining = slices.DeleteFunc(remaining, func(n string) bool { return n == name })
	}

	return nil
}

// stillLost asks the disk again whether name's root disk is marked, holding the lease's lock,
// which a launch of the name holds throughout.
func (p *Provider) stillLost(ctx context.Context, watcher spaceWatcher, name string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, stillLostBound)
	defer cancel()

	lock := p.lockForStops
	if lock == nil {
		lock = p.lockLease
	}

	unlock, err := lock(ctx, name)
	if err != nil {
		return false, err
	}
	defer unlock()

	return watcher.StillLost(ctx, name)
}

// poolAnswer is one read of a pool: what it says lost writes, or why it could not be read.
type poolAnswer struct {
	lost []string
	err  error
}

// poolRead is the channel the pool's one read in flight answers on, begun when none is: a read a
// call left going is the next call's to take up.
func (p *Provider) poolRead(ctx context.Context, watcher spaceWatcher, watches bool) <-chan poolAnswer {
	if !watches {
		return nil
	}

	p.poolMu.Lock()
	defer p.poolMu.Unlock()

	if p.poolReading == nil {
		answer := make(chan poolAnswer, 1)
		p.poolReading = answer

		go func() {
			l, err := watcher.LostWrites(ctx)
			answer <- poolAnswer{l, err}
		}()
	}

	return p.poolReading
}

// poolReadDone says the read in flight has been taken up.
func (p *Provider) poolReadDone() {
	p.poolMu.Lock()
	defer p.poolMu.Unlock()

	p.poolReading = nil
}

// owedEnd is a notice for the first guest egress owes an end that this provider finds, by its own
// Find, never the whole List: one jail that cannot be read keeps no other's stop back.
func (p *Provider) owedEnd(ctx context.Context, endings func() []string) *provider.InterruptionNotice {
	if endings == nil {
		return nil
	}

	find := p.findForStops
	if find == nil {
		find = p.Find
	}

	// READ ONCE: what is owed is one answer, the one its instances were found for.
	owed := endings()

	var instances []*Instance

	for _, key := range owed {
		inst, ok, err := find(ctx, key)
		if err != nil || !ok {
			continue
		}

		instances = append(instances, inst)
	}

	if len(instances) == 0 {
		return nil
	}

	// ITS OWN REPEATS: these instances are not the whole inventory a full pool's are pruned by.
	return p.egressStops.next(instances, nil, owed, time.Now())
}

// next is a notice for the first listed guest owed a stop, by its root disk's name (lost) or
// its egress key (ending), that was not named within poolStopRepeat, forgetting the guests no
// longer listed, or nil. A full pool is named first.
func (s *poolStops) next(instances []*Instance, lost, ending []string, now time.Time) *provider.InterruptionNotice {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.last == nil {
		s.last = map[string]time.Time{}
	}

	listed := map[string]bool{}
	for _, inst := range instances {
		listed[inst.ID] = true
	}

	for id := range s.last {
		if !listed[id] {
			delete(s.last, id)
		}
	}

	for _, cause := range []struct {
		names          []string
		action, reason string
	}{
		{lost, "root-pool-full", lease.RootPoolFullReason},
		{ending, "egress-unrestored", lease.EgressUnrestoredReason},
	} {
		for _, inst := range instances {
			if !slices.Contains(cause.names, inst.Name) {
				continue
			}

			if at, ok := s.last[inst.ID]; ok && now.Sub(at) < poolStopRepeat {
				continue
			}

			s.last[inst.ID] = now

			return &provider.InterruptionNotice{InstanceID: inst.ID, Action: cause.action, Reason: cause.reason}
		}
	}

	return nil
}

// forget drops when id was last named, so the next poll may name it again.
func (s *poolStops) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.last, id)
}

// AcknowledgeInterruption has nothing to acknowledge: the disk's marks are the record.
func (*Provider) AcknowledgeInterruption(context.Context, *provider.InterruptionNotice) error {
	return nil
}
