package uplink

import (
	"maps"
	"math"
	"time"
)

// A RISE THAT LASTS IS READ ONCE THIS HOST HAS GONE QUIET. A queue this host made
// drains then; a path that grew longer stays as long, and so does somebody else's
// queue. Read as a queue, a path that grew about 16 ms had a node cut to the floor and
// held at 12 to 14 Mbit/s for two and a half hours of a line that carried 91, because
// a cut only lowers a Limit and only a probe the host fills raises it (2026-12-22,
// #2470). Three readings:
//
// OWN QUEUE: it drained. The lines its cuts found stand.
//
// LONGER PATH: it stayed, and the provider's first router, which sits past the
// access line's queues, did not rise with it. The round trips of the quiet minute
// are the new baselines and the lines the rise's cuts found are given back. Only for
// a router proved to show this line's queues, each way (proofs).
//
// CAN'T TELL: anything else, another's queue included. The baselines stand, and each
// line the rise's cuts lowered drifts back (drift), slowly and only while the line
// shows nothing.
const (
	// quietRounds is how many rounds in a row the host must move under MinBlame each
	// way before a rise is read: a minute, so one lull in a neighbour's bursts is not
	// read as this host's queue draining. drainRounds of them are the queue's to
	// drain in.
	quietRounds, drainRounds = 120, 20
	// mostRounds is the share of those rounds that must agree for "stayed", for
	// "drained", and for what the router showed.
	mostRounds = 0.9
	// unreadAfter is how long a rise that never cleared waits for a quiet minute.
	unreadAfter = 10 * time.Minute
	// proofRounds is how many times the router must have answered in this host's own
	// queue, a second apart (routerEvery), and proofAge how long having risen in them is trusted.
	proofRounds = 3
	proofAge    = 72 * time.Hour
	// driftPerMinute is how fast a Limit drifts back: 12 Mbit/s to 84 in 40 minutes.
	driftPerMinute = 1.05
	// driftHold is how long a queue or a loss stops a drift, doubled each time.
	driftHold, driftHoldMost = 5 * time.Minute, time.Hour
)

// lineReading is what a lasting rise was taken for, and why.
type lineReading struct {
	at        time.Time
	what, why string
}

const (
	readOwn    = "own queue"
	readPath   = "longer path"
	readUnsure = "can't tell"
)

// proof is when a router was last seen to rise with the reflectors in this host's own
// queue, up and down. EACH WAY APART: a router can sit past the queue of one
// direction and before the other's, and a neighbour's may be either.
type proof struct {
	Router string    `json:"router"`
	Up     time.Time `json:"up"`
	Down   time.Time `json:"down"`
}

func (p proof) holds(router string, at time.Time) bool {
	fresh := func(t time.Time) bool { return !t.IsZero() && !t.After(at) && at.Sub(t) <= proofAge }

	return router != "" && p.Router == router && fresh(p.Up) && fresh(p.Down)
}

// drift is a Limit on its way back to To after a rise nobody could read. From is
// where it started, or was cut to since: above it, Bloat is halved. Hold is how long
// the next queue or loss stops it, until Until.
type drift struct {
	To    float64       `json:"to_mbit"`
	From  float64       `json:"from_mbit"`
	Hold  time.Duration `json:"hold"`
	Until time.Time     `json:"until"`
	calm  int
}

func (d *Direction) drifted() bool { return d.drift.To > 0 && d.Limit > d.drift.From }

// rise is a queue the reflectors confirmed, from its first confirmed round until it
// is read. Its baselines are those of its start, since the live ones follow it.
type rise struct {
	at         time.Time
	baselines  map[string]time.Duration
	router     string
	routerBase time.Duration
	// before is each direction's Limit before the rise's cuts, or after the last of
	// them the round trip alone did not call for; peak what it had moved, for one
	// with no Limit; lowered whether a cut has found it a line since.
	before, peak [2]float64
	lowered, cut [2]bool
	// showed counts the rounds of one direction's own queue the router answered in,
	// and rose those it had risen in.
	showed, rose [2]int
	// under is how many rounds in a row it has been down; cleared is a rise that
	// went down while the host still moved, which the next queue replaces.
	under   int
	cleared bool
	quiet   quietMinute
}

// quietMinute is what the rounds in a row this host has been quiet for showed: high
// is a rise still there, late the same past drainRounds.
type quietMinute struct {
	rounds, measured, high, late, router, routerRose int
	floor                                            map[string]time.Duration
	answers                                          map[string]int
}

func (q *quietMinute) add(o Observation, high, known bool, r *rise, line time.Duration) {
	if q.floor == nil {
		q.floor, q.answers = map[string]time.Duration{}, map[string]int{}
	}

	q.rounds++

	if known {
		q.measured++

		if high {
			q.high++

			if q.rounds > drainRounds {
				q.late++
			}
		}
	}

	if rose, ok := r.routerRise(o); ok {
		q.router++

		if rose > line {
			q.routerRose++
		}
	}

	for reflector, rtt := range o.RoundTrips {
		q.answers[reflector]++

		if least, ok := q.floor[reflector]; !ok || rtt < least {
			q.floor[reflector] = rtt
		}
	}
}

// routerRise is how far the router stands above where it was as the rise began, and
// whether that router answered this round.
func (r *rise) routerRise(o Observation) (time.Duration, bool) {
	if r.router == "" || o.RouterAddr != r.router {
		return 0, false
	}

	rtt, ok := o.Router.RoundTrips[r.router]

	return rtt - r.routerBase, ok
}

func most(n, of int) bool { return float64(n) >= mostRounds*float64(of) }

// params are the thresholds in force. WHILE A LIMIT STANDS HIGHER THAN ANYTHING PROVED
// IT MAY, half the usual rise is a queue: the drift is a guess, and the home pays for
// a wrong one.
func (c *Controller) params() Params {
	p := c.Params
	if c.Up.drifted() || c.Down.drifted() {
		p.Bloat /= 2
	}

	return p
}

// watch follows a lasting rise and reads it once it can, before the round's cuts.
func (c *Controller) watch(o Observation, v verdict, moving [2]float64, quiet bool) {
	c.noteLow(o.At)

	if !c.Params.Standing {
		return
	}

	if v.reflectorQueue && (c.rise == nil || c.rise.cleared) {
		c.rise = c.newRise(o)
	}

	c.driftBack(o, v)

	r := c.rise
	if r == nil {
		return
	}

	half := c.Params.Bloat / 2
	delay, known := o.against(r.baselines)
	high := known && delay > half

	switch {
	case high:
		r.under = 0
	case known:
		r.under++
	}

	r.cleared = r.cleared || r.under >= drainRounds && !quiet
	r.witness(c.Params, o, delay, known, moving)

	if !quiet {
		r.quiet = quietMinute{}

		if !r.cleared && o.At.Sub(r.at) >= unreadAfter {
			c.read(o.At, readUnsure, "the host was never quiet for a minute")
		}

		return
	}

	r.quiet.add(o, high, known, r, half/2)

	if r.quiet.rounds >= quietRounds {
		what, why := c.judgeRise(o.At)
		c.read(o.At, what, why)
	}
}

func (c *Controller) newRise(o Observation) *rise {
	r := &rise{at: o.At, baselines: maps.Clone(o.Baselines),
		before: [2]float64{c.Up.Limit, c.Down.Limit}, peak: [2]float64{c.Up.peak, c.Down.peak}}

	if base, ok := o.Router.Baselines[o.RouterAddr]; ok {
		r.router, r.routerBase = o.RouterAddr, base
	}

	return r
}

// witness counts what the router did in a round of one direction's own queue: only
// that direction was moving, bar the acknowledgements the other carries for it.
func (r *rise) witness(p Params, o Observation, delay time.Duration, known bool, moving [2]float64) {
	if !known || delay <= p.Bloat {
		return
	}

	for i := range moving {
		other := moving[1-i]
		if moving[i] < p.MinBlame || other >= max(p.MinBlame, ackShare*moving[i]) {
			continue
		}

		if rose, ok := r.routerRise(o); ok {
			r.showed[i]++

			if rose >= delay/2 {
				r.rose[i]++
			}
		}
	}
}

// judgeRise reads the rise by its quiet minute.
func (c *Controller) judgeRise(at time.Time) (string, string) {
	r := c.rise
	q := r.quiet

	switch {
	case !most(q.measured, q.rounds):
		return readUnsure, "the reflectors answered too few of the quiet rounds"
	case float64(q.late) <= (1-mostRounds)*float64(q.rounds-drainRounds):
		return readOwn, "it drained once the host was quiet"
	case !most(q.high, q.rounds):
		return readUnsure, "it came and went while the host was quiet"
	case r.router == "":
		return readUnsure, "it stayed, and no router past the gateway was measured as it began"
	case !most(q.router, q.rounds/routerEvery):
		return readUnsure, "it stayed, and the router past the gateway changed or answered too few rounds"
	case float64(q.routerRose) > (1-mostRounds)*float64(q.router):
		return readUnsure, "it stayed, and the router past the gateway rose with it: another's queue, or a longer path to it"
	case !c.proof.holds(r.router, at):
		return readUnsure, "it stayed, and the router past the gateway has not been seen to show this line's queue each way"
	}

	return readPath, "it stayed, and the router past the gateway did not rise"
}

// read acts on what the rise was taken for, and ends it.
func (c *Controller) read(at time.Time, what, why string) {
	r := c.rise
	c.reading, c.rise = lineReading{at, what, why}, nil

	switch what {
	case readOwn:
		c.prove(r, at)
	case readPath:
		c.Rebase = map[string]time.Duration{}

		for reflector, rtt := range r.quiet.floor {
			if 2*r.quiet.answers[reflector] >= quietRounds {
				c.Rebase[reflector] = rtt
			}
		}
	}

	for i, d := range c.directions() {
		if !r.lowered[i] {
			continue
		}

		switch what {
		case readOwn:
			// THIS HOST'S QUEUE FOUND THE LINE, so there is nothing to go back to.
			d.drift = drift{}
		case readPath:
			if r.before[i] == 0 || r.before[i] > d.Limit {
				d.Limit, d.uncarried = r.before[i], 0
			}
		case readUnsure:
			d.startDrift(r.goesBackTo(i, d), at)
		}
	}
}

// goesBackTo is the most a drift may bring a line back to: the line found before the
// rise, or with none the most it had moved in the minute before.
func (r *rise) goesBackTo(i int, d *Direction) float64 {
	if r.before[i] > 0 {
		return r.before[i]
	}

	return min(r.peak[i], d.Max)
}

func (d *Direction) startDrift(to float64, at time.Time) {
	if d.drift.To == 0 && d.Limit > 0 && to > d.Limit {
		d.drift = drift{To: to, From: d.Limit, Hold: driftHold, Until: at}
	}
}

// prove records that the router showed each direction's own queue, seen in enough of
// its rounds, cut for, and gone in the quiet minute after.
func (c *Controller) prove(r *rise, at time.Time) {
	for i, seen := range r.showed {
		if !r.cut[i] || seen < proofRounds || !most(r.rose[i], seen) {
			continue
		}

		if c.proof.Router != r.router {
			c.proof = proof{Router: r.router}
		}

		if i == 0 {
			c.proof.Up = at
		} else {
			c.proof.Down = at
		}
	}
}

// noteCuts tells the rise what this round's cuts found, was being each Limit before
// them. A CUT A LOSS OR THE GATEWAY'S STALL ALSO CALLED FOR is no doing of a longer
// path, so what it found is where the rise's own cuts are counted from.
func (c *Controller) noteCuts(v verdict, was [2]float64, cut [2]bool) {
	for i, d := range c.directions() {
		if !cut[i] {
			continue
		}

		if d.drift.To > 0 {
			d.drift.From = min(d.drift.From, d.Limit)
		}

		r := c.rise
		if r == nil {
			continue
		}

		r.cut[i] = true

		switch {
		case d.lastCause != CauseDelay || v.gateway.confirmed:
			r.before[i], r.peak[i], r.lowered[i] = d.Limit, 0, false
		case d.Limit != was[i]:
			r.lowered[i] = true
		}
	}
}

// driftBack moves each drifting Limit up a round's step, with or without traffic to
// carry it, from drainRounds in a row under half of Bloat on. A queue or a dropping
// line, whoever's it is, stops it for its hold.
func (c *Controller) driftBack(o Observation, v verdict) {
	calm := v.clear && o.Delay <= c.Params.Bloat/2

	for _, d := range c.directions() {
		f := &d.drift

		switch {
		case f.To == 0:
			continue
		case d.Limit <= 0 || d.Limit >= f.To:
			*f = drift{}

			continue
		case d.drifted() && (v.onDelay || v.onLoss):
			held := o.At.Before(f.Until)
			f.Until, f.calm = o.At.Add(f.Hold), 0
			// AND THE LINE FALLS BACK TO WHERE THE DRIFT BEGAN, the most anything proved: this
			// round's cut, if there is one, is taken from there.
			d.Limit = f.From
			d.Rate = min(d.Rate, clamp(d.Limit, d.Max))

			if !held {
				f.Hold = min(2*f.Hold, driftHoldMost)
			}

			continue
		case !calm:
			if f.calm < drainRounds {
				f.calm = 0
			}

			continue
		}

		f.calm++

		if f.calm >= drainRounds && !o.At.Before(f.Until) {
			d.Limit = min(f.To, d.Limit*math.Pow(driftPerMinute, float64(Tick)/float64(time.Minute)))
		}
	}
}

// lowShare is the share of its ceiling a Limit is far below, and lowAfter how long it
// stands there before a run says so: a line held low by a misreading looks like a slow
// one, and the one behind #2470 was found by chance.
const (
	lowShare = 0.5
	lowAfter = time.Hour
)

// noteLow keeps since when each Limit has stood under lowShare of the ceiling
// configured, or with none of what it is drifting back to. With neither, nothing says
// what the line should carry.
func (c *Controller) noteLow(at time.Time) {
	for _, d := range c.directions() {
		want := d.drift.To
		if d.Capped {
			want = d.Max
		}

		switch {
		case d.Limit <= 0 || d.Limit >= lowShare*want:
			d.low = time.Time{}
		case d.low.IsZero():
			d.low = at
		}
	}
}

// lowFor is how long d's Limit has stood far under its ceiling, once that is long
// enough to say.
func (d *Direction) lowFor(at time.Time) (time.Duration, bool) {
	if d.low.IsZero() || at.Sub(d.low) < lowAfter {
		return 0, false
	}

	return at.Sub(d.low), true
}

func (c *Controller) directions() [2]*Direction { return [2]*Direction{&c.Up, &c.Down} }

// pendingDrift is the drift a run records: the one under way, or the one an open
// rise's cuts would be left if the run ended here, since the next run's baselines are
// the risen ones and would never show it.
func (c *Controller) pendingDrift(i int, at time.Time) drift {
	d := *c.directions()[i]
	if c.rise != nil && !c.rise.cleared && c.rise.lowered[i] {
		d.startDrift(c.rise.goesBackTo(i, &d), at)
	}

	return d.drift
}

// valid is whether a recorded drift is one this shaper could have written.
func (f drift) valid(limit float64) bool {
	return usable(f.To) && usable(f.From) && f.From <= f.To && limit > 0 &&
		f.Hold >= driftHold && f.Hold <= driftHoldMost
}
