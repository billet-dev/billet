package uplink

import (
	"math"
	"time"
)

// account is how often a signal, the loss rule's dropping line (verdict.onLoss)
// or a delay past Bloat, showed in the rounds this host was quiet in, those one
// direction could be blamed in at or under the line it found, and those it
// probed past it in, each
// count halving every Params.AccountHalfLife of rounds. It says whether a
// signal no longer than an access line's own blip is this host's to cut for
// (caused, withheld).
//
// AN ACCESS LINE DROPS AND SPIKES ON ITS OWN, and a cut for that helps nobody
// and finds the line low. On the reference node, from 2026-12-01 to 12-08, a
// round lost a probe in 0.28% of the rounds of five minutes whose download
// averaged under 5 Mbit/s, and in 0.32% and 0.21% of those averaging 50 to 80
// and over 80: no more often with the host busy than quiet, while 159 of the
// week's 236 cuts were taken on loss. In one hour of 12-08 a Mac behind the same
// gateway saw each of the node's five cuts follow, within a second, a one-second
// loss or spike at the provider's first hops with the gateway clean, while the
// node moved 48 to 67 Mbit/s of a line that measures about 190 down. A loss
// this host causes shows while it moves what the line carries more often than
// while it is quiet; one that is the line's own shows as often in both.
//
// THE QUIET ROUNDS ARE WHAT GIVE PERMISSION, never their absence: a record with
// too few of them, or too few that showed the signal, cannot say how often the
// line does it alone, and the signal cuts as it always did. A quiet round is the
// HOST's, both directions under MinBlame: one direction's quiet beside the
// other's overrun would count the host's own loss as the line's.
//
// A ROUND IS JUDGED AGAINST ROUNDS LIKE IT: one probing past the line it found,
// or climbing with none found yet, where an overrun happens, against the
// probes; any other busy one against the busy rounds. In the package's line
// model a download overran a 500 Mbit/s line that drops in 5.7% of its busy
// rounds when one account held both, against 2.6% without the accounts: the
// rounds at the line, many and clear, outweighed the probes' overrun, and the
// loss read as the line's own.
//
// AND NOTHING LONGER THAN A BLIP IS WITHHELD (Params.Blip), NOR ONE THAT RECURS
// (Params.Recur): a mean over hours cannot see a line that shrank under the one
// found, a neighbour's traffic sharing it, or an overrun gentle enough to dilute
// in it, and each of those lasts as long as the traffic does, or comes back in
// bursts seconds apart, where the line's own blips lasted a second and came
// minutes apart. The span is read from rounds that lost any probe, so one
// reflector that drops its replies now and then keeps a span long and withholds
// nothing: the could-not-tell side.
type account struct {
	Quiet       float64 `json:"quiet_rounds"`
	QuietHits   float64 `json:"quiet_hits"`
	Busy        float64 `json:"busy_rounds"`
	BusyHits    float64 `json:"busy_hits"`
	Probing     float64 `json:"probing_rounds"`
	ProbingHits float64 `json:"probing_hits"`
}

// band is where a round falls for an account.
type band int

const (
	bandNone band = iota
	bandQuiet
	bandBusy
	bandProbing
)

// bandOf is the band a direction moving moving is in: QUIET while the host
// moves under MinBlame each way (quiet); PROBING at ProbeFull of the lower of
// its rate and its line or more with the rate past the line, or with no line
// found, where an overrun happens; BUSY in any other round the direction could
// be blamed in (MinBlame and Busy of its peak); and NONE otherwise, a direction
// carrying a trickle beside the host's other traffic, which is never cut and
// would otherwise draw the busy share toward the quiet one.
func (c *Controller) bandOf(d *Direction, moving float64, quiet bool) band {
	p := c.Params

	line := d.Rate
	if d.Limit > 0 {
		line = min(line, d.Limit)
	}

	switch {
	case quiet:
		return bandQuiet
	case moving < p.MinBlame || moving < p.Busy*d.peak:
		return bandNone
	case moving >= p.ProbeFull*line && (d.Limit <= 0 || d.Rate > d.Limit):
		return bandProbing
	}

	return bandBusy
}

// counted is the account aged by one round, with the round, in band b,
// showing the signal or not, added.
func (a account) counted(p Params, b band, hit bool) account {
	a = a.aged(p, Tick)

	h := 0.0
	if hit {
		h = 1
	}

	switch b {
	case bandQuiet:
		a.Quiet, a.QuietHits = a.Quiet+1, a.QuietHits+h
	case bandBusy:
		a.Busy, a.BusyHits = a.Busy+1, a.BusyHits+h
	case bandProbing:
		a.Probing, a.ProbingHits = a.Probing+1, a.ProbingHits+h
	}

	return a
}

// aged is the account with every count halved for each AccountHalfLife in
// elapsed.
func (a account) aged(p Params, elapsed time.Duration) account {
	if p.AccountHalfLife <= 0 || elapsed <= 0 {
		return a
	}

	f := math.Exp2(-float64(elapsed) / float64(p.AccountHalfLife))
	a.Quiet, a.QuietHits, a.Busy, a.BusyHits = a.Quiet*f, a.QuietHits*f, a.Busy*f, a.BusyHits*f
	a.Probing, a.ProbingHits = a.Probing*f, a.ProbingHits*f

	return a
}

// caused is whether the signal, in a round of band b, is this host's to cut
// for: it shows in rounds of that band at least Correlation times as often as
// in quiet ones. Could-not-tell is yes: too few quiet rounds, too few of them
// that showed it, or no round of b counted.
func (a account) caused(p Params, b band) bool {
	rounds, hits := a.Busy, a.BusyHits
	if b == bandProbing {
		rounds, hits = a.Probing, a.ProbingHits
	}

	if !a.quietKnown(p) || rounds <= 0 {
		return true
	}

	return hits/rounds >= p.Correlation*a.QuietHits/a.Quiet
}

// owned is whether the signal is shown to be the direction's own, never only not known
// to be the line's: enough quiet rounds, and in the busy ones at least Correlation times
// as often.
func (a account) owned(p Params) bool {
	rounds, hits := a.Busy+a.Probing, a.BusyHits+a.ProbingHits

	return a.Quiet >= float64(p.QuietNeed/Tick) && hits > 0 && hits/rounds >= p.Correlation*a.QuietHits/a.Quiet
}

// quietKnown is whether the quiet rounds are enough to say how often the line
// shows the signal on its own.
func (a account) quietKnown(p Params) bool {
	return a.Quiet >= float64(p.QuietNeed/Tick) && a.QuietHits >= p.QuietHits
}

// share is how often the signal showed in a band's rounds, or not a number
// when none were counted.
func share(hits, rounds float64) float64 {
	if rounds <= 0 {
		return math.NaN()
	}

	return hits / rounds
}

// blipSpan is how many rounds apart a signal's first and last showing may be
// and still be no longer than a blip.
func (p Params) blipSpan() int {
	return int(p.Blip / Tick)
}

// span is how many rounds apart the first and the last true of window are, or
// -1 when none is.
func span(window []bool) int {
	first, last := -1, -1

	for i, b := range window {
		if b {
			if first < 0 {
				first = i
			}

			last = i
		}
	}

	if first < 0 {
		return -1
	}

	return last - first
}

// valid is whether a recorded account is one this shaper could have written:
// finite, not negative, with no more hits than rounds.
func (a account) valid() bool {
	for _, x := range []float64{a.Quiet, a.QuietHits, a.Busy, a.BusyHits, a.Probing, a.ProbingHits} {
		if math.IsNaN(x) || math.IsInf(x, 0) || x < 0 {
			return false
		}
	}

	return a.QuietHits <= a.Quiet && a.BusyHits <= a.Busy && a.ProbingHits <= a.Probing
}
