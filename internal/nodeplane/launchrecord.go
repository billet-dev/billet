package nodeplane

import (
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/nodeapi"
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
	// Heard is when it last answered one at all, a draining host's refusal included, which
	// says nothing against it and that it has not stopped.
	Heard time.Time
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
	// ended by the plane, or given up on before its time was out.
	launchUntaken launchAnswer = iota
	// launchTurnedAway is one a draining host answered, whose drain is no failure.
	launchTurnedAway
	launchCarried
	launchRefused
	launchSilent
)

// launchSent records a launch as it is queued, and returns what its end is told to. THE
// FIRST END TOLD IS THE ONE KEPT, so each is told where it happens, under the plane's own
// lock, and a late answer comes after the silence it corrects. CONSTANT WORK, since that
// lock holds up every poll.
func (p *Plane) launchSent(tier, host string) func(launchAnswer) {
	r := &p.launches

	r.mu.Lock()
	defer r.mu.Unlock()

	// KEPT WHILE IT IS OPEN, so its end is told to the record its beginning was.
	h := r.ofLocked(tier, host)
	h.Open++
	ended := false

	return func(answer launchAnswer) {
		now := p.now()

		r.mu.Lock()
		defer r.mu.Unlock()

		if ended {
			return
		}

		ended = true
		h.Open--
		h.say(answer, now)
	}
}

// ofLocked is one host's record, made where there is none. Caller holds r.mu.
func (r *launchRecord) ofLocked(tier, host string) *HostLaunches {
	if r.at == nil {
		r.at = map[string]map[string]*HostLaunches{}
	}
	if r.at[tier] == nil {
		r.at[tier] = map[string]*HostLaunches{}
	}
	if r.at[tier][host] == nil {
		r.at[tier][host] = &HostLaunches{}
	}

	return r.at[tier][host]
}

// say dates one answer.
func (h *HostLaunches) say(answer launchAnswer, now time.Time) {
	switch answer {
	case launchCarried:
		h.Carried, h.Heard = now, now
	case launchRefused:
		h.Refused, h.Heard = now, now
	case launchTurnedAway:
		h.Heard = now
	case launchSilent:
		h.Silent = now
	case launchUntaken:
	}
}

// launchAnswerOf is what a host's own answer to a launch says of it.
func launchAnswerOf(res *nodeapi.CommandResult) launchAnswer {
	switch {
	case res.OK:
		return launchCarried
	case res.Draining && !res.Custody:
		return launchTurnedAway
	default:
		return launchRefused
	}
}

// told tells a launch's end to the record, and is nothing for any other command.
func (pend *pending) told(answer launchAnswer) {
	if pend.answered != nil {
		pend.answered(answer)
	}
}

// Launches is how each host has answered this plane's launches of a tier. IT FORGETS THE
// HOSTS LONG GONE, here rather than where a launch is sent: that waits on nothing, and a
// tier that launches nothing more is still read.
func (p *Plane) Launches(tier string) map[string]HostLaunches {
	p.launches.mu.Lock()
	defer p.launches.mu.Unlock()

	p.launches.forgetLocked(tier, p.now().Add(-launchesKeptFor))

	out := map[string]HostLaunches{}

	for host, h := range p.launches.at[tier] {
		out[host] = *h
	}

	return out
}

// launchAnsweredLate records what a host said of a launch the plane had stopped waiting for,
// which it had counted as silent: a host that answers has not stopped. ONE GIVEN UP ON BEFORE
// ITS TIME dated nothing, so its host may have been forgotten since.
func (p *Plane) launchAnsweredLate(tier, host string, answer launchAnswer) {
	now := p.now()

	p.launches.mu.Lock()
	defer p.launches.mu.Unlock()

	p.launches.ofLocked(tier, host).say(answer, now)
}

// forgetLocked drops a tier's every host with nothing open that was last heard from, or last
// silent, before before. Caller holds r.mu.
func (r *launchRecord) forgetLocked(tier string, before time.Time) {
	for host, h := range r.at[tier] {
		if h.Open == 0 && h.Heard.Before(before) && h.Silent.Before(before) {
			delete(r.at[tier], host)
		}
	}
}
