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
type account struct {
	Quiet       float64 `json:"quiet_rounds"`
	QuietHits   float64 `json:"quiet_hits"`
	Filling     float64 `json:"filling_rounds"`
	FillingHits float64 `json:"filling_hits"`
}

// band is where a round falls for an account: quiet, filling its line, or
// neither, which no account counts.
type band int

const (
	bandNone band = iota
	bandQuiet
	bandFilling
)

// bandOf is the band a direction moving moving is in, against its rate and the
// line it found: QUIET under a tenth of the lower of the two (lossShare), or
// under MinBlame, where a cut is never taken for the line's queue anyway;
// FILLING at ProbeFull of it or more, where CAKE holds the traffic back or the
// line does, and an overrun can happen. Between, it is neither: a host moving a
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
	case moving >= p.ProbeFull*line:
		return bandFilling
	}

	return bandNone
}

// count ages the account by one round and adds the round, in band b, showing
// the signal or not.
func (a *account) count(p Params, b band, hit bool) {
	if half := float64(p.AccountHalfLife / Tick); half > 0 {
		f := math.Exp2(-1 / half)
		a.Quiet, a.QuietHits, a.Filling, a.FillingHits = a.Quiet*f, a.QuietHits*f, a.Filling*f, a.FillingHits*f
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
	}
}

// caused is whether the signal is this host's to cut for: it shows while the
// direction fills its line at least Correlation times as often as while it is
// quiet. Could-not-tell is yes: too few quiet rounds, too few of them that
// showed it, or no filling round counted.
func (a account) caused(p Params) bool {
	if a.Quiet < float64(p.QuietNeed/Tick) || a.QuietHits < p.QuietHits || a.Filling <= 0 {
		return true
	}

	return a.FillingHits/a.Filling >= p.Correlation*a.QuietHits/a.Quiet
}

// known is whether caused had enough quiet rounds to answer from them, for the
// report.
func (a account) known(p Params) bool {
	return a.Quiet >= float64(p.QuietNeed/Tick) && a.QuietHits >= p.QuietHits && a.Filling > 0
}

// share is how often the signal showed in a band's rounds, or not a number
// when none were counted.
func share(hits, rounds float64) float64 {
	if rounds <= 0 {
		return math.NaN()
	}

	return hits / rounds
}

// persistRounds is how many rounds in a row a delay must show before it is a
// queue: enough that the first and the last are at least Persist apart.
func (p Params) persistRounds() int {
	return int(p.Persist/Tick) + 1
}

// lastAll is whether the last n of window are all true.
func lastAll(window []bool, n int) bool {
	if n <= 0 {
		return true
	}

	if len(window) < n {
		return false
	}

	for _, b := range window[len(window)-n:] {
		if !b {
			return false
		}
	}

	return true
}

// valid is whether a recorded account is one this shaper could have written:
// finite, not negative, with no more hits than rounds.
func (a account) valid() bool {
	for _, x := range []float64{a.Quiet, a.QuietHits, a.Filling, a.FillingHits} {
		if math.IsNaN(x) || math.IsInf(x, 0) || x < 0 {
			return false
		}
	}

	return a.QuietHits <= a.Quiet && a.FillingHits <= a.Filling
}
