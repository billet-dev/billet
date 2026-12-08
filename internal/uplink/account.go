package uplink

import "math"

// account is how often a signal, a lost probe or a delay past Bloat, showed in
// the rounds one direction filled its line and in those it was quiet, each
// count halving every Params.AccountHalfLife of rounds. It says whether the
// signal is this host's to cut for (caused).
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
// this host causes fills a line only while it moves what the line carries, so it
// shows there more often than while the host is quiet; one that is the line's
// own shows as often in both.
//
// THE QUIET ROUNDS ARE WHAT GIVE PERMISSION, never their absence: a record with
// too few of them, or too few that showed the signal, cannot say how often the
// line does it alone, and the signal cuts as it always did.
//
// AND A ROUND IS JUDGED AGAINST ROUNDS LIKE IT: one probing past the line it
// found, or climbing with none found yet, where an overrun happens, against the
// probes; one held at its line, which the line has carried, against those. In
// the package's line model a download overran a 500 Mbit/s line that drops in
// 5.7% of its busy rounds when one account held both, against 2.6% without the
// accounts: the rounds at the line, many and clear, outweighed the probes'
// overrun, and the loss read as the line's own.
type account struct {
	Quiet       float64 `json:"quiet_rounds"`
	QuietHits   float64 `json:"quiet_hits"`
	Filling     float64 `json:"filling_rounds"`
	FillingHits float64 `json:"filling_hits"`
	Probing     float64 `json:"probing_rounds,omitempty"`
	ProbingHits float64 `json:"probing_hits,omitempty"`
}

// band is where a round falls for an account: quiet, filling its line, or
// neither, which no account counts.
type band int

const (
	bandNone band = iota
	bandQuiet
	bandFilling
	bandProbing
)

// bandOf is the band a direction moving moving is in, against its rate and the
// line it found: QUIET under a tenth of the lower of the two (lossShare), or
// under MinBlame, where a cut is never taken for the line's queue anyway;
// PROBING at ProbeFull of it or more with the rate past the line, or with no
// line found, where an overrun happens; FILLING the same with the rate at or
// under the line, which has carried it. Between, it is neither: a host moving a
// third of its line can fill nothing, and counted as filling it would dilute
// the rounds that can.
func (c *Controller) bandOf(d *Direction, moving float64) band {
	p := c.Params

	line := d.Rate
	if d.Limit > 0 {
		line = min(line, d.Limit)
	}

	switch {
	case moving < max(p.MinBlame, lossShare*line):
		return bandQuiet
	case moving >= p.ProbeFull*line && (d.Limit <= 0 || d.Rate > d.Limit):
		return bandProbing
	case moving >= p.ProbeFull*line:
		return bandFilling
	}

	return bandNone
}

// counted is the account aged by one round, with the round, in band b,
// showing the signal or not, added.
func (a account) counted(p Params, b band, hit bool) account {
	if half := float64(p.AccountHalfLife / Tick); half > 0 {
		f := math.Exp2(-1 / half)
		a.Quiet, a.QuietHits, a.Filling, a.FillingHits = a.Quiet*f, a.QuietHits*f, a.Filling*f, a.FillingHits*f
		a.Probing, a.ProbingHits = a.Probing*f, a.ProbingHits*f
	}

	h := 0.0
	if hit {
		h = 1
	}

	switch b {
	case bandQuiet:
		a.Quiet, a.QuietHits = a.Quiet+1, a.QuietHits+h
	case bandFilling:
		a.Filling, a.FillingHits = a.Filling+1, a.FillingHits+h
	case bandProbing:
		a.Probing, a.ProbingHits = a.Probing+1, a.ProbingHits+h
	}

	return a
}

// caused is whether the signal, in a round of band b, is this host's to cut
// for: it shows in rounds of that band at least Correlation times as often as
// in quiet ones. Could-not-tell is yes: too few quiet rounds, too few of them
// that showed it, or no round of b counted. A round in neither band, or a quiet
// one, is never blamed anyway (move), and is judged as filling.
func (a account) caused(p Params, b band) bool {
	rounds, hits := a.Filling, a.FillingHits
	if b == bandProbing {
		rounds, hits = a.Probing, a.ProbingHits
	}

	if !a.quietKnown(p) || rounds <= 0 {
		return true
	}

	return hits/rounds >= p.Correlation*a.QuietHits/a.Quiet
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

// persistSpan is how many rounds apart the first and the last delayed reading
// of a window must be for its delay to have held Persist.
func (p Params) persistSpan() int {
	return int(p.Persist / Tick)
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
	for _, x := range []float64{a.Quiet, a.QuietHits, a.Filling, a.FillingHits, a.Probing, a.ProbingHits} {
		if math.IsNaN(x) || math.IsInf(x, 0) || x < 0 {
			return false
		}
	}

	return a.QuietHits <= a.Quiet && a.FillingHits <= a.Filling && a.ProbingHits <= a.Probing
}
