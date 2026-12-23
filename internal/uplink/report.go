package uplink

import (
	"context"
	"log/slog"
	"math"
	"slices"
	"time"
)

// reportEvery is how often a run says where it holds the line. A run logs a
// cut when it takes one and nothing else, so a day with no cut said nothing at
// all: not the rate CAKE held, not what the host moved under it, not whether
// the line showed any queue. A shaper with no ceiling holds a line nobody
// configured, and this is where an operator reads it (2026-10-18: eleven hours
// uncapped on the reference node with no cut, and no way to tell from its
// journal whether the line was never full or was full and unseen).
const reportEvery = 5 * time.Minute

// lineReport is what a run saw since its last report: the rounds, what each
// direction moved, and how many rounds showed a queue, lost a probe, saw the
// gateway stall or measured nothing, with the cuts taken. askedGateway is
// whether any of them asked one, so the stalls it counted are reported though
// the route has since lost it.
type lineReport struct {
	askedGateway                           bool
	from                                   time.Time
	rounds, delayed, lossy, stalled, blind int
	cuts, withheld                         int
	peak, total                            [2]float64
	delays                                 []time.Duration
}

// observe adds one round: its probes, whether it asked a gateway and what that
// said, and what each direction moved over the throughput window, up first.
func (r *lineReport) observe(p Params, sample Sample, asked bool, gateway Sample, moving [2]float64) {
	r.rounds++
	r.askedGateway = r.askedGateway || asked

	for i, mbit := range moving {
		r.peak[i] = max(r.peak[i], mbit)
		r.total[i] += mbit
	}

	switch {
	case len(sample.Probes) == 0:
		r.blind++
	case sample.Lost() > 0:
		r.lossy++
	}

	if sample.DelayKnown {
		r.delays = append(r.delays, sample.Delay)

		if sample.Delay > p.Bloat {
			r.delayed++
		}
	}

	if gateway.DelayKnown && gateway.Delay > p.Bloat {
		r.stalled++
	}
}

// due is whether a report is owed at at.
func (r *lineReport) due(at time.Time) bool { return at.Sub(r.from) >= reportEvery }

// log says what the rounds since the last report saw, beside the rates CAKE
// holds (applied) and the lines ctl has found, and starts the next report at at.
// Unsure is a change tc refused partway, after which what CAKE holds is not
// known, and is said as such rather than as the rates last applied.
func (r *lineReport) log(ctx context.Context, log *slog.Logger, at time.Time, applied [2]float64, unsure bool,
	ctl *Controller,
) {
	mean := func(i int) float64 {
		if r.rounds == 0 {
			return 0
		}

		return r.total[i] / float64(r.rounds)
	}

	held := func(key string, mbit float64) slog.Attr {
		if unsure {
			return slog.String(key, "unknown")
		}

		return slog.Float64(key, round(mbit))
	}

	attrs := []slog.Attr{
		slog.Duration("over", at.Sub(r.from).Round(time.Second)),
		held("up_mbit", applied[0]), held("down_mbit", applied[1]),
		slog.Float64("up_limit_mbit", round(ctl.Up.Limit)), slog.Float64("down_limit_mbit", round(ctl.Down.Limit)),
		slog.Float64("up_peak_mbit", round(r.peak[0])), slog.Float64("down_peak_mbit", round(r.peak[1])),
		slog.Float64("up_mean_mbit", round(mean(0))), slog.Float64("down_mean_mbit", round(mean(1))),
		slog.Int("rounds", r.rounds), slog.Int("delayed_rounds", r.delayed), slog.Int("lossy_rounds", r.lossy),
		slog.Int("blind_rounds", r.blind), slog.Int("cuts", r.cuts), slog.Int("withheld_rounds", r.withheld),
		r.percentile("delay_p50", 50), r.percentile("delay_p95", 95),
		whose("up_loss", ctl.Params, ctl.Up.loss), whose("down_loss", ctl.Params, ctl.Down.loss),
		whose("up_delay", ctl.Params, ctl.Up.delay), whose("down_delay", ctl.Params, ctl.Down.delay),
	}
	if r.askedGateway {
		attrs = append(attrs, slog.Int("gateway_stalled_rounds", r.stalled))
	}

	attrs = append(attrs, standingAttrs(ctl, at)...)

	log.LogAttrs(ctx, slog.LevelInfo, "the line since the last report", attrs...)

	*r = lineReport{from: at}
}

// standingAttrs says what the last lasting rise was read as and why, whether the
// provider's first router is trusted to tell one, where each Limit is drifting back
// to, and how long one has stood far under its ceiling.
func standingAttrs(ctl *Controller, at time.Time) []slog.Attr {
	attrs := []slog.Attr{slog.String("last_rise", "none")}
	if r := ctl.reading; r.what != "" {
		attrs = []slog.Attr{slog.String("last_rise", r.what), slog.String("last_rise_because", r.why),
			slog.Duration("last_rise_ago", at.Sub(r.at).Round(time.Second))}
	}

	attrs = append(attrs, slog.Bool("router_trusted", ctl.proof.holds(ctl.proof.Router, at)))

	for i, key := range []string{"up", "down"} {
		d := ctl.directions()[i]
		if d.drift.To > 0 {
			attrs = append(attrs, slog.Float64(key+"_drifts_to_mbit", round(d.drift.To)))
		}

		if low, ok := d.lowFor(at); ok {
			attrs = append(attrs, slog.Duration(key+"_far_below_ceiling_for", low.Round(time.Second)))
		}
	}

	return attrs
}

// whose says whose a signal no longer than a blip in a busy round at the line
// is taken to be (account): "host" when it is cut for, from the rounds that
// show so, "line" when the quiet rounds show it as often, and "unknown" while
// there are too few of them to say, cut for as always; with how often it
// showed while the direction was busy, probed past its line and the host was
// quiet, in percent of those rounds. A probing round is judged against the
// probing ones, which the verdict here does not say.
func whose(key string, p Params, a account) slog.Attr {
	verdict := "unknown"

	switch {
	case !a.quietKnown(p) || a.Busy <= 0:
	case a.caused(p, bandBusy):
		verdict = "host"
	default:
		verdict = "line"
	}

	pct := func(key string, hits, rounds float64) slog.Attr {
		v := share(hits, rounds)
		if math.IsNaN(v) {
			return slog.String(key, "none")
		}

		return slog.Float64(key, math.Round(v*1e5)/1e3)
	}

	return slog.Group(key, slog.String("whose", verdict), pct("busy_pct", a.BusyHits, a.Busy),
		pct("probing_pct", a.ProbingHits, a.Probing), pct("quiet_pct", a.QuietHits, a.Quiet))
}

// percentile is the reflectors' delay at the pth percentile of the rounds that
// measured one, by nearest rank (the smallest delay at least p percent of them
// reach, so the median of an even count is the lower middle one), or that none
// did.
func (r *lineReport) percentile(key string, p int) slog.Attr {
	if len(r.delays) == 0 {
		return slog.String(key, "unmeasured")
	}

	sorted := slices.Clone(r.delays)
	slices.Sort(sorted)
	rank := max(1, (len(sorted)*p+99)/100)

	return slog.Duration(key, sorted[rank-1].Round(100*time.Microsecond))
}
