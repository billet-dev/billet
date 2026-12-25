package nodeplane

import (
	"sync"

	"github.com/billet-dev/billet/internal/alloc"
)

// openLaunches is each launch this plane has sent, or is about to, and has no answer to.
// THE LEDGER CANNOT SAY IT: a lease is launching until a job starts on its runner, so a
// launch that hangs reads there as a runner that waits for its job.
type openLaunches struct {
	mu sync.Mutex
	at map[string]openLaunch
}

type openLaunch struct{ tier, host string }

// launchOpened records a launch, and returns what ends it.
func (p *Plane) launchOpened(lease *alloc.Lease, host string) func() {
	p.launches.mu.Lock()
	defer p.launches.mu.Unlock()

	if p.launches.at == nil {
		p.launches.at = map[string]openLaunch{}
	}

	id := lease.ID
	p.launches.at[id] = openLaunch{lease.Tier, host}

	return func() {
		p.launches.mu.Lock()
		defer p.launches.mu.Unlock()

		delete(p.launches.at, id)
	}
}

// OpenLaunches is a tier's launches no host has answered, each lease with its host. A
// plane that has just begun to serve knows none of those the one before it sent.
func (p *Plane) OpenLaunches(tier string) map[string]string {
	p.launches.mu.Lock()
	defer p.launches.mu.Unlock()

	out := map[string]string{}

	for id, launch := range p.launches.at {
		if launch.tier == tier {
			out[id] = launch.host
		}
	}

	return out
}
