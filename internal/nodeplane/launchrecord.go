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
	// at is by tier and then by host.
	at map[string]map[string]*HostLaunches
}

// launchesKeptFor is how long a host's last answer is kept, longer than any reader looks
// back. A deployment that rents its hosts names a new one with every order.
const launchesKeptFor = time.Hour

// launchAnswer is what became of one launch, a closed set.
type launchAnswer int

const (
	// launchUntaken is one that says nothing of its host: withdrawn before the host took it,
	// turned away because the host drains, or given up on before its time was out.
	launchUntaken launchAnswer = iota
	launchCarried
	launchRefused
	launchSilent
)

// launchSent records a launch as it is queued, and returns what its end is told to.
func (p *Plane) launchSent(tier, host string) func(launchAnswer) {
	r := &p.launches

	r.mu.Lock()
	defer r.mu.Unlock()

	r.forgetLocked(p.now().Add(-launchesKeptFor))

	if r.at == nil {
		r.at = map[string]map[string]*HostLaunches{}
	}
	if r.at[tier] == nil {
		r.at[tier] = map[string]*HostLaunches{}
	}
	if r.at[tier][host] == nil {
		r.at[tier][host] = &HostLaunches{}
	}

	// KEPT WHILE IT IS OPEN, so its end is told to the record its beginning was.
	h := r.at[tier][host]
	h.Open++

	return func(answer launchAnswer) {
		now := p.now()

		r.mu.Lock()
		defer r.mu.Unlock()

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

	for host, h := range p.launches.at[tier] {
		out[host] = *h
	}

	return out
}

// launchAnsweredLate records what a host said of a launch the plane had stopped waiting for,
// which it had counted as silent: a host that answers has not stopped.
func (p *Plane) launchAnsweredLate(tier, host string, carried bool) {
	now := p.now()

	p.launches.mu.Lock()
	defer p.launches.mu.Unlock()

	h := p.launches.at[tier][host]

	switch {
	case h == nil:
	case carried:
		h.Carried = now
	default:
		h.Refused = now
	}
}

// forgetLocked drops every host with nothing open whose last answer is from before before.
// Caller holds r.mu.
func (r *launchRecord) forgetLocked(before time.Time) {
	for tier, hosts := range r.at {
		for host, h := range hosts {
			if h.Open == 0 && h.Carried.Before(before) && h.Refused.Before(before) && h.Silent.Before(before) {
				delete(hosts, host)
			}
		}

		if len(hosts) == 0 {
			delete(r.at, tier)
		}
	}
}
