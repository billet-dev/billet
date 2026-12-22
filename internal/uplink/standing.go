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
// OWN QUEUE: it drained, then or while the host was still moving. The lines its cuts
// found stand.
//
// LONGER PATH: it stayed, and the provider's first router, which sits past the
// access line's queues, did not rise with it. The round trips of the quiet minute
// are the new baselines and the lines the rise's cuts found are given back. Only for
// a router proved to show this line's queues, each way (proofs).
//
// CAN'T TELL: anything else, another's queue included. The baselines stand, and each
// line the rise's cuts lowered drifts back (drift), slowly and only while the line
// shows nothing. The rise stays open, so what stays up is never measured again from a
// baseline that has followed it.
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
	// toldMost is how long one nobody could read stays open under bursts that never let
	// it be seen to end; the next is measured from the baselines as they are then.
	toldMost = time.Hour
	// proofRounds is how many times the router must have answered in this host's own
	// queues, a second apart (routerEvery), over proofQueues of them at least, since a
	// cut drains one in a second or two and somebody else's can end by chance as it
	// does. proofAge is how long having risen in them is trusted.
	proofRounds, proofQueues = 3, 2
	proofAge                 = 72 * time.Hour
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

// showing is what a router has shown in one direction's own queues since it was last
// proved: how many, since when, its answers in them and those that had risen.
type showing struct {
	router               string
	since                time.Time
	queues, showed, rose int
}

// calmRouter is where the router stood in the last round it answered with the
// reflectors under a quarter of Bloat, and their round trips in that round.
type calmRouter struct {
	addr  string
	base  time.Duration
	trips map[string]time.Duration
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
	// carried is the least moved in the last clear rounds, up to drainRounds of them.
	carried float64
	clear   int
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
	// cut is whether the round trip alone called for one of a direction filling its
	// line, found what it moved at the first, and lastCut when the last cut on the
	// round trip alone was, whatever it moved.
	found   [2]float64
	lastCut time.Time
	// showed counts the rounds of one direction's own queue the router answered in,
	// and rose those it had risen in.
	showed, rose [2]int
	// under is how many rounds in a row it has been down; told is a rise already read
	// as can't tell, still open until it goes or the baselines have followed it.
	under int
	told  bool
	// least is the lowest it has stood while up, and stood where this round has it: a
	// queue on top of whatever the rise is stands over Bloat above the least. cuts are
	// those the round trip alone called for.
	least, stood time.Duration
	cuts         [2][]riseCut
	quiet        quietMinute
}

// riseCut is a cut taken in a rise: where the rise stood, the Bloat it was taken on and
// the Limit it left.
type riseCut struct {
	stood, bloat time.Duration
	limit        float64
}

// onTop is whether a cut taken with the rise at stood was for a queue on top of it.
func (r *rise) onTop(stood, bloat time.Duration) bool { return stood-r.least > bloat }

// givesBack is the most a longer path may bring direction i's line back to: where it
// was before, and no more than a queue on top of the path found. Zero is none found.
func (r *rise) givesBack(i int) float64 {
	to := r.before[i]

	for _, cut := range r.cuts[i] {
		if r.onTop(cut.stood, cut.bloat) && (to == 0 || cut.limit < to) {
			to = cut.limit
		}
	}

	return to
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
// a wrong one. One answer for a whole round, though its fall back ends the drift.
func (c *Controller) params() Params {
	p := c.Params
	if c.halved {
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

	if v.reflectorQueue && c.rise == nil {
		c.rise = c.newRise(o)
	}

	c.driftBack(o, v, moving)
	c.noteRouter(o)

	r := c.rise
	if r == nil {
		return
	}

	half := c.Params.Bloat / 2
	delay, known := o.against(r.baselines)
	high := known && delay > half

	switch {
	case !known:
	case high && (!r.told || o.Delay > half):
		r.under = 0
	default:
		r.under++
	}

	// A ROUND THAT MEASURED NOTHING leaves it where it stood.
	if known {
		r.stood = 0
	}

	if high {
		if r.least == 0 || delay < r.least {
			r.least = delay
		}

		r.stood = delay
	}

	c.witness(r, o, delay, known, moving)

	switch {
	case r.told && (r.under >= drainRounds || o.At.Sub(r.at) >= toldMost):
		c.rise = nil

		return
	case !quiet && r.under >= drainRounds:
		c.drained(o.At)

		return
	case !quiet:
		r.quiet = quietMinute{}

		if !r.told && o.At.Sub(r.at) >= unreadAfter {
			c.read(o.At, readUnsure, "the host was never quiet for a minute", false)
		}

		return
	}

	r.quiet.add(o, high, known, r, half/2)

	if r.quiet.rounds >= quietRounds {
		what, why := c.judgeRise(o.At)
		c.read(o.At, what, why, true)
	}
}

// drained ends a rise that went while the host still moved. THE LINES ITS CUTS FOUND
// STAND, whatever comes later: a milder rise an hour on is not this one. One no cut was
// taken in found nothing, and is not worth a line in the journal.
func (c *Controller) drained(at time.Time) {
	r := c.rise
	if r.lastCut.IsZero() {
		c.rise = nil

		return
	}

	went := at.Add(-time.Duration(r.under) * Tick)
	c.read(at, readOwn, "it drained while the host was still moving", went.Sub(r.lastCut) <= drainRounds*Tick)
}

// noteRouter keeps where the router stands on a line that shows nothing. A BASELINE
// FIRST TAKEN IN A QUEUE hides the queue: a router's address that changed and came
// back during one would otherwise read as never having risen. AS MEASURED IN THIS
// ROUND, not as the baselines had it before: the router is asked half as often, and in
// the first round of a lull its baseline is still the queue's.
func (c *Controller) noteRouter(o Observation) {
	if rtt, ok := o.Router.RoundTrips[o.RouterAddr]; ok && o.DelayKnown && o.Delay <= c.Params.Bloat/4 {
		c.calm = calmRouter{o.RouterAddr, min(rtt, o.Router.Baselines[o.RouterAddr]), maps.Clone(o.RoundTrips)}
	}
}

func (c *Controller) newRise(o Observation) *rise {
	r := &rise{at: o.At, baselines: maps.Clone(o.Baselines),
		before: [2]float64{c.Up.Limit, c.Down.Limit}, peak: [2]float64{c.Up.peak, c.Down.peak}}

	// AND ONLY WHERE THE REFLECTORS THEN STOOD CLOSE TO THESE BASELINES: further above
	// them, the line was in a queue then and the router's with it. A quarter of Bloat out
	// at most, so a router in a queue the rise can still show rises past its own line.
	then, known := Sample{RoundTrips: c.calm.trips, Probes: o.Probes}.against(o.Baselines)
	if known && then <= c.Params.Bloat/4 {
		r.router, r.routerBase = c.calm.addr, c.calm.base
	}

	return r
}

// witness counts what the router did in a round of one direction's own queue: only
// that direction was moving, bar the acknowledgements the other carries for it, and
// enough of what it was let; and the gateway, where there is one, answered and had not
// risen, since what stands behind a stalled one rises with it.
func (c *Controller) witness(r *rise, o Observation, delay time.Duration, known bool, moving [2]float64) {
	p := c.Params
	if !known || delay <= p.Bloat || o.Gateway.Delay > p.Bloat/2 || len(o.Gateway.Baselines) > 0 && !o.Gateway.DelayKnown {
		return
	}

	for i, d := range c.directions() {
		if moving[i] < p.Full*c.let(i, d) {
			continue
		}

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

// read acts on what the rise was taken for, and ends it unless nobody could tell; own
// is whether a queue that drained did so as this host's would.
func (c *Controller) read(at time.Time, what, why string, own bool) {
	r := c.rise
	again := r.told

	if what == readUnsure {
		r.told, r.under, r.quiet = true, 0, quietMinute{}
	} else {
		c.rise = nil
	}

	// ONCE UNREAD, WHAT ENDS IT LATER SAYS NOTHING OF WHOSE IT WAS: only a longer path
	// proved after all is news.
	if !again || what == readPath {
		c.reading = lineReading{at, what, why}
	} else if what == readOwn {
		return
	}

	switch what {
	case readOwn:
		if own {
			c.prove(r, at)
		} else {
			// ANOTHER'S, by when it went: it ends no drift.
			return
		}
	case readPath:
		c.Rebase = map[string]time.Duration{}

		for reflector, rtt := range r.quiet.floor {
			if 2*r.quiet.answers[reflector] >= quietRounds {
				c.Rebase[reflector] = rtt
			}
		}
	}

	for i, d := range c.directions() {
		switch {
		case what == readOwn && r.cut[i] && r.lowered[i]:
			// THIS HOST'S QUEUE FOUND THE LINE, so there is nothing to go back to.
			d.drift = drift{}
		case what == readOwn && r.cut[i]:
			d.capDrift(c.Params.Near * r.found[i])
		case !r.lowered[i]:
		case what == readPath:
			if to := r.givesBack(i); to == 0 || to > d.Limit {
				d.Limit, d.uncarried = to, 0
			}
		case what == readUnsure:
			d.startDrift(r.goesBackTo(i, d), at)
		}
	}
}

// capDrift lets a drift go no further than to, just under where the line was found full
// since it began: from there a probe finds it, as from any line found.
func (d *Direction) capDrift(to float64) {
	if d.drift.To == 0 {
		return
	}

	d.drift.To = min(d.drift.To, to)
	if d.drift.To <= d.Limit {
		d.drift = drift{}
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

// prove counts what the router showed in a queue of each direction's own: cut for on
// the round trip alone, drained after, and in a direction whose delays show at least
// Correlation times as often as in the host's quiet rounds, which a neighbour's do
// not. Enough of them and it is proved, or no longer.
func (c *Controller) prove(r *rise, at time.Time) {
	for i, d := range c.directions() {
		if r.router == "" || r.showed[i] == 0 || !r.cut[i] || !d.delay.owned(c.Params) {
			continue
		}

		t := &c.shown[i]
		if t.router != r.router || at.Sub(t.since) > proofAge {
			*t = showing{router: r.router, since: at}
		}

		t.queues, t.showed, t.rose = t.queues+1, t.showed+r.showed[i], t.rose+r.rose[i]
		if t.queues < proofQueues || t.showed < proofRounds {
			continue
		}

		when, rose := at, most(t.rose, t.showed)
		*t = showing{}

		switch {
		case !rose && c.proof.Router != r.router:
			continue
		case !rose:
			when = time.Time{}
		case c.proof.Router != r.router:
			c.proof = proof{Router: r.router}
		}

		if i == 0 {
			c.proof.Up = when
		} else {
			c.proof.Down = when
		}
	}
}

// let is what direction i was let through before the queue there is now: its rate as the
// episode opened, or Near of the line it had, since a cut taken on light traffic leaves
// the rate low long after the queue has gone. A drifting line is a guess, and where it
// began is not.
func (c *Controller) let(i int, d *Direction) float64 {
	line := d.drift.From
	if d.drift.To == 0 && c.rise != nil {
		line = c.rise.before[i]
	}

	return max(d.opened, c.Params.Near*line)
}

// noteCuts tells the rise and the drift what this round's cuts found, was being each
// Limit before them and moving what each direction moved. A CUT A LOSS OR THE GATEWAY'S
// STALL ALSO CALLED FOR is no doing of a longer path: what it found is where the rise's
// own cuts are counted from, and no drift goes past it. NOR IS ONE FOR A QUEUE ON TOP OF
// A RISE already read as can't tell.
//
// ONLY A DIRECTION FILLING ITS LINE FINDS IT, as where a cut finds a Limit: light
// traffic in a neighbour's burst says nothing of how far a drift may go. By what it was
// let before the queue (let), since a cut brings the rate down to whatever was moving.
func (c *Controller) noteCuts(at time.Time, v verdict, was, moving [2]float64, cut [2]bool) {
	for i, d := range c.directions() {
		if !cut[i] {
			continue
		}

		r := c.rise
		filled := moving[i] >= foundShare*c.let(i, d) && moving[i] >= ackShare*moving[1-i]
		found := d.lastCause != CauseDelay || v.gateway.confirmed || r != nil && r.told && r.onTop(r.stood, c.params().Bloat)

		if d.drift.To > 0 {
			d.drift.From = min(d.drift.From, d.Limit)
			if found && filled {
				d.capDrift(c.Params.Near * moving[i])
			}
		}

		if r == nil {
			continue
		}

		if found {
			r.before[i], r.peak[i], r.lowered[i] = d.Limit, 0, false

			continue
		}

		if filled && !r.cut[i] {
			r.cut[i], r.found[i] = true, moving[i]
		}

		r.lastCut = at
		r.cuts[i] = append(r.cuts[i], riseCut{r.stood, c.params().Bloat, d.Limit})
		r.lowered[i] = r.lowered[i] || d.Limit != was[i]
	}
}

// driftBack moves each drifting Limit up a round's step, with or without traffic to
// carry it, from drainRounds in a row under half of Bloat on. A queue or a dropping
// line, whoever's it is, stops it for its hold, or for the shortest while it has not
// yet begun.
func (c *Controller) driftBack(o Observation, v verdict, moving [2]float64) {
	half := c.Params.Bloat / 2
	calm, sign := v.clear && o.Delay <= half, v.onDelay || v.onLoss

	for i, d := range c.directions() {
		f := &d.drift

		// WHAT THE LINE CARRIED CLEAR FOR TEN SECONDS IS PROVED, so nothing falls back
		// under it: no probe runs while the drift itself is raising the rate.
		switch {
		case !calm:
			f.clear = 0
		case f.clear == 0:
			f.carried, f.clear = moving[i], 1
		default:
			f.carried, f.clear = min(f.carried, moving[i]), f.clear+1
		}

		if f.To > 0 && f.clear >= drainRounds {
			f.From, f.clear = max(f.From, min(f.carried, d.Limit)), 0
		}

		switch {
		case f.To == 0:
			continue
		case d.Limit <= 0 || d.Limit >= f.To:
			*f = drift{}

			continue
		case sign && !d.drifted():
			f.calm = 0
			if least := o.At.Add(driftHold); f.Until.Before(least) {
				f.Until = least
			}

			continue
		case sign:
			held := o.At.Before(f.Until)
			f.Until, f.calm = o.At.Add(f.Hold), 0
			c.Fell[i] = true
			// AND THE LINE FALLS BACK TO WHERE THE DRIFT BEGAN, the most anything proved: this
			// round's cut, if there is one, is taken from there.
			d.Limit = f.From
			d.Rate = min(d.Rate, clamp(d.Limit, d.Max))

			if !held {
				f.Hold = min(2*f.Hold, driftHoldMost)
			}

			continue
		case !calm:
			// A STRAY LOST PROBE ENDS NO CALM once there has been enough; a delay does.
			if f.calm < drainRounds || o.DelayKnown && o.Delay > half {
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
	if c.rise != nil && c.rise.lowered[i] {
		d.startDrift(c.rise.goesBackTo(i, &d), at)
	}

	return d.drift
}

// valid is whether a recorded drift is one this shaper could have written.
func (f drift) valid(limit float64) bool {
	return usable(f.To) && usable(f.From) && f.From <= f.To && limit > 0 &&
		f.Hold >= driftHold && f.Hold <= driftHoldMost
}
