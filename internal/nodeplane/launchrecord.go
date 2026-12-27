package nodeplane

import (
	"sync"
	"time"
)

// HostLaunches is how one host has answered this plane's launches of one tier. The ledger
// cannot say it: a lease is launching until a job starts on its runner, so a launch that
// hangs reads there as a runner that waits for its job.
type HostLaunches struct {
	// Open is how many it has been sent and has not answered.
	Open int
	// Carried, Refused and Silent are when it last carried one out, last answered that it
	// could not, and last let one's time pass without an answer; each zero for never.
	// SILENT IS NOT AN ANSWER: such a launch may be running, or its host may be frozen.
	Carried, Refused, Silent time.Time
}

// launchRecord is what each host answered. It decides nothing, and a plane that has just
// begun to serve knows nothing of the launches the one before it sent.
type launchRecord struct {
	mu sync.Mutex
	at map[launchKey]*HostLaunches
}

type launchKey struct{ tier, host string }

// launchAnswer is what became of one launch, a closed set.
type launchAnswer int

const (
	// launchUntaken is one that says nothing of its host: never sent, withdrawn before the
	// host took it, or turned away because the host drains.
	launchUntaken launchAnswer = iota
	launchCarried
	launchRefused
	launchSilent
)

// launchSent records a launch, and returns what its end is told to.
func (p *Plane) launchSent(tier, host string) func(launchAnswer) {
	r := &p.launches

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.at == nil {
		r.at = map[launchKey]*HostLaunches{}
	}

	key := launchKey{tier, host}
	if r.at[key] == nil {
		r.at[key] = &HostLaunches{}
	}

	r.at[key].Open++

	return func(answer launchAnswer) {
		now := p.now()

		r.mu.Lock()
		defer r.mu.Unlock()

		h := r.at[key]
		h.Open--

		switch answer {
		case launchCarried:
			h.Carried = now
		case launchRefused:
			h.Refused = now
		case launchSilent:
			h.Silent = now
		case launchUntaken:
		}
	}
}

// Launches is how each host has answered this plane's launches of a tier.
func (p *Plane) Launches(tier string) map[string]HostLaunches {
	p.launches.mu.Lock()
	defer p.launches.mu.Unlock()

	out := map[string]HostLaunches{}

	for key, h := range p.launches.at {
		if key.tier == tier {
			out[key.host] = *h
		}
	}

	return out
}
