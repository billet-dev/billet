package node

import (
	"context"

	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/usage"
)

// AdoptedMemory is, for each lease in custody whose guest is proved running now, the
// bytes of the host's memory that guest holds (usage.Reader.HeldMemory). It is ONE READ,
// and a guarded node's memory reading carries the lesser of two, one on each side of
// MemAvailable's, so that what an adopted guest has taken is not counted against the
// reading a second time (#2564).
//
// THE PROOF IS THE GUEST'S OWN PROCESS: the backend named it and proved it the
// instance's (a microVM's VMM by its jail, a container's init by its cgroup), and it is
// asked again, by its start time, on both sides of every read. A lease whose guest is not
// proved, or whose memory could not be read, is left out, and its whole charge counts.
// Read outside mu: a slow read holds up nothing but the report.
func (r *Runner) AdoptedMemory() map[string]int64 {
	r.mu.Lock()
	targets := make(map[string]usage.Target, len(r.custody))
	for lease, c := range r.custody {
		if t := c.memory.Load(); t != nil {
			targets[lease] = *t
		}
	}
	r.mu.Unlock()

	held := make(map[string]int64, len(targets))
	for lease, t := range targets {
		if bytes, err := r.counters.HeldMemory(t); err == nil {
			held[lease] = bytes
		}
	}

	return held
}

// adoptedTarget asks the backend where an adopted guest's counters are, and keeps the
// answer with its custody entry, which reads its memory by it.
func (r *Runner) adoptedTarget(
	ctx context.Context, src provider.UsageSource, leaseID string, inst *provider.Instance,
) (usage.Target, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageReportLimit)
	defer cancel()

	found, err := src.UsageTarget(ctx, inst.ID)
	if err != nil {
		return usage.Target{}, err
	}
	t := usageTargetOf(found)

	r.mu.Lock()
	defer r.mu.Unlock()
	if entry := r.custody[leaseID]; entry != nil {
		entry.memory.Store(&t)
	}

	return t, nil
}

// locateMemory finds where a held guest's memory is read, unless its entry knows: at its
// adoption, when nothing else asked the backend, and at each tend that finds it running
// until the backend has said. A backend that cannot say costs a guarded node's reading
// its precision and nothing else.
func (r *Runner) locateMemory(ctx context.Context, leaseID string, inst *provider.Instance) {
	src, ok := r.provider.(provider.UsageSource)
	if !ok {
		return
	}

	r.mu.Lock()
	entry := r.custody[leaseID]
	r.mu.Unlock()
	if entry == nil || entry.memory.Load() != nil {
		return
	}

	if _, err := r.adoptedTarget(ctx, src, leaseID, inst); err != nil {
		r.log.Debug("could not find an adopted guest's process; a memory guard counts its whole charge "+
			"against this host, and the next tend asks again", "name", inst.Name, "lease", leaseID, "error", err)
	}
}
