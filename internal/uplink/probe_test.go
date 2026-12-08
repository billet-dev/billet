package uplink

import (
	"math"
	"testing"
	"time"
)

// carrying steps c through rounds from..to with a clear line, the download
// moving what carry says for the rate it holds, and reports the rate after each.
func carrying(c *Controller, from, to int, carry func(rate float64) float64) []float64 {
	var rates []float64

	for n := from; n < to; n++ {
		c.Step(moving(n, 1, carry(c.Down.Rate), time.Millisecond))
		rates = append(rates, c.Down.Rate)
	}

	return rates
}

// A PROBE PAST THE LINE IS ONE STEP, AND FALLS BACK WHEN THE LINE CARRIED
// NOTHING MORE: a download the line holds at 400, under a rate at the line it
// found there, tests 408.5 and returns to 400, the line unmoved, and waits
// twice as long at the line after each such probe, to sixteen ProbeEvery. It
// once climbed on to the ceiling for as long as CAKE was full, which on the
// reference node held the download above the line it had found in 75% of five
// minutes (2026-11-29 to 12-07).
func TestAProbePastTheLineIsOneStepAndFallsBackUnlessCarried(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	c := newController()
	c.Down.Rate, c.Down.Limit = 400, 400
	top := 400*p.ProbeRaise + 0.5

	rates := carrying(c, 0, 15*minute, func(rate float64) float64 { return min(rate, 400) })

	above := 0
	var starts []int
	for i, rate := range rates {
		if rate > top {
			t.Fatalf("round %d probed the line of 400 to %.2f, past the one step to %.2f", i, rate, top)
		}

		if rate > 400 {
			above++
		}

		if rate > 400 && (i == 0 || rates[i-1] <= 400) {
			starts = append(starts, i)
		}

		if i > 0 && rate < rates[i-1] && rate != 400 {
			t.Errorf("round %d fell back to %.2f, want the line's 400", i, rate)
		}
	}

	if c.Down.Limit != 400 {
		t.Errorf("a line that carried 400 and no more was moved to %.2f", c.Down.Limit)
	}

	// EACH PROBE LASTS PROBEEVERY, AND THE WAIT AT THE LINE AFTER IT DOUBLES, from
	// twice ProbeEvery to sixteen times: probes 30, 50, 90, 170 and then 170 s
	// apart, to the round.
	every := int(p.ProbeEvery / Tick)
	want := []int{3 * every, 5 * every, 9 * every, 17 * every, 17 * every}
	if len(starts) < len(want)+1 {
		t.Fatalf("fifteen minutes at a line that carried no more probed %d times, want at least %d: it "+
			"stopped probing", len(starts), len(want)+1)
	}
	for k, gap := range want {
		if got := starts[k+1] - starts[k]; got != gap {
			t.Errorf("probe %d came %d rounds after the one before, want %d", k+2, got, gap)
		}
	}

	// SO ABOVE THE LINE ABOUT ONE ROUND IN SEVENTEEN once the wait is longest.
	if share := float64(above) / float64(len(rates)); share > 0.1 {
		t.Errorf("the rate stood above a line that carried no more in %.1f%% of the rounds, want at most 10%%",
			100*share)
	}
}

// A PROBE THE LINE CARRIED, OR A CUT AT THE LINE, ENDS THE DOUBLING: after
// either, at a line that carries no more, the probes come as they did at first,
// the second at most five ProbeEvery after the first, where the doubling three
// refused probes left would hold it seventeen. A CUT WHILE A PROBE STANDS PAST
// THE LINE IS THAT PROBE REFUSED, and the doubling goes on, so a gateway that
// drops is not overrun by a probe every ProbeEvery.
func TestACarriedProbeOrACutEndsTheDoubling(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	every := int(p.ProbeEvery / Tick)

	for _, c := range []struct {
		name  string
		reset func(t *testing.T, c *Controller, n int) int
		ended bool
	}{
		{"a probe the line carried", func(t *testing.T, c *Controller, n int) int {
			t.Helper()

			// THE LINE CARRIES THE NEXT PROBE: what moves follows the rate, past 400.
			for end := n + 17*every; n < end && c.Down.Limit == 400; n++ {
				c.Step(moving(n, 1, c.Down.Rate, time.Millisecond))
			}

			if c.Down.Limit == 400 {
				t.Fatal("the line carried nothing past 400: the case this is about did not arise")
			}

			return n
		}, true},
		{"a cut at the line", func(t *testing.T, c *Controller, n int) int {
			t.Helper()

			// THE PROBE STANDING FALLS BACK FIRST.
			for end := n + 2*every; n < end && c.Down.Rate > 400; n++ {
				c.Step(moving(n, 1, min(c.Down.Rate, 400), time.Millisecond))
			}

			if c.Down.Rate != 400 {
				t.Fatalf("the probe standing did not fall back: %.2f", c.Down.Rate)
			}

			// AND THE WINDOWS CLEAR OF ITS ROUNDS before the cut.
			for end := n + DefaultParams().Window + 1; n < end; n++ {
				c.Step(moving(n, 1, 400, time.Millisecond))
			}

			for end := n + 3; n < end; n++ {
				c.Step(moving(n, 5, 400, 30*time.Millisecond))
			}

			if c.Cause == CauseNone {
				t.Fatal("a full queue under the download did not cut it: the case this is about did not arise")
			}

			return n
		}, true},
		{"a cut while a probe stands", func(t *testing.T, c *Controller, n int) int {
			t.Helper()

			if c.Down.Rate <= 400 {
				t.Fatalf("no probe stands: %.2f", c.Down.Rate)
			}

			for end := n + 3; n < end; n++ {
				c.Step(moving(n, 5, 400, 30*time.Millisecond))
			}

			if c.Cause == CauseNone {
				t.Fatal("a full queue under the download did not cut it: the case this is about did not arise")
			}

			return n
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			ctl := newController()
			ctl.Down.Rate, ctl.Down.Limit = 400, 400

			// THREE PROBES THE LINE DID NOT CARRY.
			n := len(carrying(ctl, 0, 3*every+5*every+9*every+2,
				func(rate float64) float64 { return min(rate, 400) }))
			if ctl.Down.uncarried < 3 {
				t.Fatalf("three probes the line did not carry left the doubling at %d", ctl.Down.uncarried)
			}

			n = c.reset(t, ctl, n)

			// THEN A LINE THAT CARRIES NO MORE THAN IT DOES NOW.
			line := ctl.Down.Limit
			rates := carrying(ctl, n, n+60*every, func(rate float64) float64 { return min(rate, line) })

			var starts []int
			for i := 1; i < len(rates); i++ {
				if rates[i] > line && rates[i-1] <= line {
					starts = append(starts, i)
				}
			}
			if len(starts) < 2 {
				t.Fatalf("thirty minutes after %s at a line of %.1f probed past it %d times, want at least 2",
					c.name, line, len(starts))
			}
			if gap := starts[1] - starts[0]; c.ended && gap > 5*every {
				t.Errorf("after %s the second probe came %d rounds after the first, want at most %d: the "+
					"doubling went on", c.name, gap, 5*every)
			} else if !c.ended && gap < 17*every {
				t.Errorf("after %s the second probe came %d rounds after the first, want the %d the doubling "+
					"holds it to: the cut ended it", c.name, gap, 17*every)
			}
		})
	}
}

// TRAFFIC CARRIED PAST THE LINE MOVES THE LINE UP, and the next probe goes one
// step past the new one: a download that follows CAKE's rate, the line
// carrying all of it, climbs ProbeRaise a ProbeEvery, never more than one step
// past what it has carried.
func TestTrafficCarriedPastTheLineMovesItUp(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	c := newController()
	c.Down.Rate, c.Down.Limit = 400, 400

	// EACH ROUND'S RATE NO MORE THAN ONE PROBE PAST THE LINE AS IT STOOD BEFORE
	// THE ROUND: a carried round moves the line to what moved, never further.
	rounds := int(p.ProbeEvery / Tick)
	before := c.Down.Rate
	for n := range 6 * rounds {
		line := c.Down.Limit
		c.Step(moving(n, 1, c.Down.Rate, time.Millisecond))

		if c.Down.Rate < before {
			t.Errorf("round %d fell back from %.2f to %.2f though the line carried every probe", n, before,
				c.Down.Rate)
		}
		if top := line*p.ProbeRaise + 0.5; c.Down.Rate > top+1e-9 {
			t.Errorf("round %d took the rate to %.2f, past one probe above the line of %.2f it began at, %.2f",
				n, c.Down.Rate, line, top)
		}

		before = c.Down.Rate
	}

	if c.Down.Limit <= 430 {
		t.Fatalf("a minute of a clear line carrying every probe left it at %.2f from 400", c.Down.Limit)
	}

	// AND NO FASTER THAN ONE PROBE A PROBEEVERY: six in the minute at most.
	most := 400.0
	for range 6 {
		most = most*p.ProbeRaise + 0.5
	}
	if c.Down.Limit > most+1e-6 {
		t.Errorf("a minute of carried probes moved the line to %.2f, past the %.2f six probes reach",
			c.Down.Limit, most)
	}
}

// A PROBE NOTHING WANTED FALLS BACK TOO, ProbeEvery after it and not before: a
// burst that ends leaves the rate at the line, so the next burst meets the line
// and not a rate the last one climbed to. And a rate the line never carried,
// as one a release before this left at its ceiling, falls back at once.
func TestAProbeNothingWantedFallsBackAfterProbeEvery(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	c := newController()
	c.Down.Rate, c.Down.Limit = 400, 400

	// ONE PROBE, carried by nothing more than the line.
	c.Step(moving(0, 1, 400, time.Millisecond))
	probe := c.Down.Rate
	if probe <= 400 {
		t.Fatalf("a clear round at the line probed nothing: %.2f", probe)
	}

	rounds := int(p.ProbeEvery / Tick)
	rates := carrying(c, 1, 2*rounds, func(float64) float64 { return 5 })

	for i, rate := range rates[:rounds-1] {
		if rate != probe {
			t.Fatalf("round %d, within ProbeEvery of the probe, moved it from %.2f to %.2f", i+1, probe, rate)
		}
	}
	// THE ROUND PROBEEVERY AFTER IT, to the round.
	if at := rates[rounds-1]; at != 400 {
		t.Errorf("ProbeEvery after a probe nothing wanted the rate is %.2f, want the line's 400", at)
	}

	// THE CEILING A RELEASE BEFORE THIS CLIMBED TO, the reference node's 100
	// over a line of 87, is not kept a round.
	legacy := newController()
	legacy.Down = Direction{Max: 100, Rate: 100, Limit: 87}
	legacy.Step(moving(0, 1, 50, time.Millisecond))
	if legacy.Down.Rate != 87 {
		t.Errorf("a rate of 100 over a line of 87, 50 moving, is %.2f after a round, want 87",
			legacy.Down.Rate)
	}

	// NEVER BELOW FLOOR, though a record resumed a line under it.
	low := newController()
	low.Down = Direction{Max: 10000, Rate: Floor, Limit: 5}
	low.Step(moving(0, 1, 3, time.Millisecond))
	if low.Down.Rate != Floor {
		t.Errorf("a rate of %.0f over a resumed line of 5, 3 moving, fell to %.2f, below the floor", Floor,
			low.Down.Rate)
	}
}

// A PROBE IS CARRIED ONLY BY ALL OF ITS OWN ROUNDS: every one clear, and the
// least it moved in them at least halfway from the line to the probe, the
// rounds whose window still holds the traffic from before the raise left out.
// Carried whole, the line is the probe; carried past halfway, the line is the
// least it carried and the rate stays, a probe from there; anything else falls
// back to the line, which stays.
func TestAProbeIsCarriedOnlyByAllOfItsOwnRounds(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	every := int(p.ProbeEvery / Tick)
	lag := int(rateWindow / Tick)
	probe := 400*p.ProbeRaise + 0.5

	for _, c := range []struct {
		name        string
		round       func(n int) (mbit float64, delay time.Duration)
		limit, rate float64
	}{
		{name: "carried whole", round: func(int) (float64, time.Duration) { return probe, time.Millisecond },
			limit: probe, rate: probe},
		{name: "one round over Bloat", round: func(n int) (float64, time.Duration) {
			if n == every/2 {
				return probe, 20 * time.Millisecond
			}

			return probe, time.Millisecond
		}, limit: 400, rate: 400},
		{name: "one round short of halfway", round: func(n int) (float64, time.Duration) {
			if n == every-2 {
				return 400 + 0.45*(probe-400), time.Millisecond
			}

			return probe, time.Millisecond
		}, limit: 400, rate: 400},
		{name: "past halfway, not whole", round: func(int) (float64, time.Duration) {
			return 400 + 0.6*(probe-400), time.Millisecond
		}, limit: 400 + 0.6*(probe-400), rate: probe},
		{name: "a few rounds whose demand dipped", round: func(n int) (float64, time.Duration) {
			if n >= every-3 && n < every {
				return 300, time.Millisecond
			}

			return probe, time.Millisecond
		}, limit: probe, rate: probe},
		{name: "nearly whole", round: func(int) (float64, time.Duration) {
			return 400 + 0.95*(probe-400), time.Millisecond
		}, limit: probe, rate: probe},
		{name: "the window's lag left out", round: func(n int) (float64, time.Duration) {
			if n < lag {
				return 400, time.Millisecond
			}

			return probe, time.Millisecond
		}, limit: probe, rate: probe},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			ctl := newController()
			ctl.Down.Rate, ctl.Down.Limit = 400, 400

			ctl.Step(moving(0, 1, 400, time.Millisecond))
			if ctl.Down.Rate != probe {
				t.Fatalf("a clear round at the line probed to %.2f, want %.2f", ctl.Down.Rate, probe)
			}

			for n := 1; n <= every; n++ {
				mbit, delay := c.round(n)
				ctl.Step(moving(n, 1, mbit, delay))

				if n < every && ctl.Down.Rate != probe {
					t.Fatalf("round %d, within ProbeEvery of the probe, moved it to %.2f", n, ctl.Down.Rate)
				}
			}

			if math.Abs(ctl.Down.Limit-c.limit) > 1e-5 || ctl.Down.Rate != c.rate {
				t.Errorf("ProbeEvery after the probe the line is %.3f and the rate %.3f, want %.3f and %.3f",
					ctl.Down.Limit, ctl.Down.Rate, c.limit, c.rate)
			}
		})
	}
}

// A PROBE CARRIED PAST HALFWAY GOES ON AS A PROBE OF ITS OWN, judged on its own
// rounds from there: when nothing more wants it, ProbeEvery at the line it
// carried before it falls back; and when the next probe follows at once, that
// probe's rounds are its own, the lag of its raise left out.
func TestAProbeCarriedPastHalfwayGoesOnAsAProbe(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	every := int(p.ProbeEvery / Tick)
	probe := 400*p.ProbeRaise + 0.5
	partial := 400 + 0.6*(probe-400)

	// partly carries one probe from 400, ending at round every.
	partly := func(t *testing.T) *Controller {
		t.Helper()

		c := newController()
		c.Down.Rate, c.Down.Limit = 400, 400
		c.Step(moving(0, 1, 400, time.Millisecond))

		for n := 1; n <= every; n++ {
			c.Step(moving(n, 1, partial, time.Millisecond))
		}

		if math.Abs(c.Down.Limit-partial) > 1e-5 || c.Down.Rate != probe {
			t.Fatalf("a probe carried 60%% of the way left the line at %.3f and the rate at %.3f, want %.3f "+
				"and %.3f: the case this is about did not arise", c.Down.Limit, c.Down.Rate, partial, probe)
		}

		return c
	}

	t.Run("nothing more wanted", func(t *testing.T) {
		t.Parallel()

		c := partly(t)
		for n := every + 1; n <= 2*every; n++ {
			c.Step(moving(n, 1, 300, time.Millisecond))

			if n < 2*every && c.Down.Rate != probe {
				t.Fatalf("round %d, within ProbeEvery of the partial carry, moved the rate to %.2f", n,
					c.Down.Rate)
			}
		}

		if math.Abs(c.Down.Rate-partial) > 1e-5 {
			t.Errorf("ProbeEvery after the partial carry, nothing wanting it, the rate is %.3f, want the %.3f "+
				"carried", c.Down.Rate, partial)
		}
	})

	t.Run("the next probe at once", func(t *testing.T) {
		t.Parallel()

		c := partly(t)
		c.Step(moving(every+1, 1, probe, time.Millisecond))
		next := c.Down.Rate
		if next <= probe {
			t.Fatalf("the round after the partial carry probed nothing: %.2f", next)
		}

		// CARRIED WHOLE BUT FOR THE ROUND THE LAG OF ITS RAISE STILL HOLDS: the
		// partial carry's start is a round before the raise.
		lag := int(rateWindow / Tick)
		for n := every + 2; n <= 2*every+1; n++ {
			mbit := next
			if n == every+lag {
				mbit = partial
			}

			c.Step(moving(n, 1, mbit, time.Millisecond))
		}

		if c.Down.Limit != next {
			t.Errorf("a probe to %.3f carried whole but for its raise's lag left the line at %.3f, want %.3f",
				next, c.Down.Limit, next)
		}
	})
}

// A ROUND THAT MEASURED NOTHING SETTLES NOTHING, a could-not-tell holding both
// rates; the next that measured the line does.
func TestARoundThatMeasuredNothingSettlesNothing(t *testing.T) {
	t.Parallel()

	c := newController()
	c.Down = Direction{Max: 100, Rate: 100, Limit: 87}

	c.Step(probed(0, 1, 50, Sample{}))
	if c.Down.Rate != 100 {
		t.Fatalf("a round that counted no reflector settled the rate to %.2f", c.Down.Rate)
	}

	c.Step(moving(1, 1, 50, time.Millisecond))
	if c.Down.Rate != 87 {
		t.Errorf("the next round, which measured the line, left the rate at %.2f, want the line's 87",
			c.Down.Rate)
	}
}

// A CLIMB THE LINE CARRIES PART OF IS ONE CAKE IS GIVEN, through the real
// stepper: a probe carried past halfway moves the line to what it carried and
// leaves the rate, so the next probe's top stands less than two percent above
// the rate, and only resting there gives it to CAKE.
func TestACarriedClimbIsOneCAKEIsGiven(t *testing.T) {
	t.Parallel()

	r := newRig(t, &fakeProber{reflectors: three, rtt: func(int) map[string]time.Duration { return idle() }}, 0)
	r.controller.Down = Direction{Max: 10000, Rate: 400, Limit: 400}
	r.st.applied[1] = 400

	applied := func() float64 {
		if len(r.sets) == 0 {
			return 400
		}

		return r.sets[len(r.sets)-1][1]
	}

	small := 0
	for range 5 * minute {
		// THE LINE CARRIES SEVEN TENTHS OF THE WAY FROM ITS LINE TO WHAT CAKE WAS
		// GIVEN.
		line, before := r.controller.Down.Limit, applied()
		r.downMbit = line + 0.7*(before-line)
		r.run(1)

		if r.controller.Down.Rate > applied() {
			t.Fatalf("the controller's rate %.2f ran ahead of what CAKE was given, %.2f", r.controller.Down.Rate,
				applied())
		}

		if now := applied(); now > before && now < before*1.02 {
			small++
		}
	}

	if small == 0 {
		t.Fatal("five minutes of partly carried probes gave CAKE no rise under two percent: the case this is " +
			"about did not arise")
	}
	if r.controller.Down.Limit < 440 {
		t.Errorf("five minutes of a line carrying seven tenths of every probe moved it from 400 to only %.1f",
			r.controller.Down.Limit)
	}
}

// A CUT DURING A PROBE TAKES THE RATE BACK TO THE LINE AT ONCE, though what it
// cut below would leave it past the line: an upload probing past a line of 40
// beside a busy download, moving 41 when the queue rises, keeps its line (its 41
// is under a twentieth of the download's 900), and a gentle cut to below the 41
// moving would leave it just over 40. It falls to 40 in the cut's own round,
// and what it moves after carries nothing for the probe the cut ended.
func TestACutDuringAProbeTakesTheRateBackToTheLine(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	c := newController()
	c.Up = Direction{Max: 10000, Rate: 40*p.ProbeRaise + 0.5, Limit: 40, lastRaise: at(0)}

	n := 1
	for ; n <= 3; n++ {
		c.Step(moving(n, 41, 900, 16*time.Millisecond))
	}

	if c.Cause == CauseNone {
		t.Fatal("the queue cut nothing: the case this is about did not arise")
	}
	if c.Up.Rate != 40 || c.Up.Limit != 40 {
		t.Fatalf("the cut left the upload at %.2f with its line at %.2f, want both at the 40 it had found",
			c.Up.Rate, c.Up.Limit)
	}

	for end := n + int((p.ProbeEvery+time.Second)/Tick); n < end; n++ {
		c.Step(moving(n, 41, 900, time.Millisecond))
	}

	if c.Up.Limit != 40 {
		t.Errorf("after the cut the upload's line is %.2f, want the 40 it had found", c.Up.Limit)
	}

	// THE NEXT PROBE WAITS TWICE PROBEEVERY FROM THE CUT, the probe it refused
	// counted and its wait begun there.
	cut := 3
	for end := cut + 4*int(p.ProbeEvery/Tick); n < end; n++ {
		c.Step(moving(n, 41, 900, time.Millisecond))

		if c.Up.Rate > 40 {
			if want := cut + 2*int(p.ProbeEvery/Tick); n != want {
				t.Errorf("the next probe came at round %d, want %d, twice ProbeEvery after the cut", n, want)
			}

			return
		}
	}

	t.Error("no probe came within four ProbeEvery of the cut")
}

// A PROBE THE REFLECTORS COULD NOT SEE IS NOT CARRIED BY THE ROUND THAT SEES IT
// AGAIN: one clear round after a probe's whole dwell went blind is too few of
// its rounds to tell, and it falls back to the line, which stays.
func TestAProbeSeenForOneRoundIsNotCarried(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	c := newController()
	c.Down.Rate, c.Down.Limit = 400, 400

	c.Step(moving(0, 1, 400, time.Millisecond))
	probe := c.Down.Rate

	every := int(p.ProbeEvery / Tick)
	for n := 1; n < every+5; n++ {
		c.Step(probed(n, 1, probe, Sample{}))
	}

	if c.Down.Rate != probe {
		t.Fatalf("blind rounds moved the probe from %.2f to %.2f", probe, c.Down.Rate)
	}

	c.Step(moving(every+5, 1, probe, time.Millisecond))
	if c.Down.Limit != 400 || c.Down.Rate != 400 {
		t.Errorf("one clear round after a blind dwell left the line at %.2f and the rate at %.2f, want both 400",
			c.Down.Limit, c.Down.Rate)
	}
}

// ONLY A PROBE THE LINE REFUSED DOUBLES THE WAIT: one that moved no more than
// the line, or saw a round over Bloat, waits twice ProbeEvery at the line before
// the next; one nothing wanted, or whose rounds could not measure the line,
// says nothing of the line and waits ProbeEvery, as a line found low would
// otherwise climb back one probe in 170 s.
func TestOnlyARefusedProbeDoublesTheWait(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	every := int(p.ProbeEvery / Tick)

	for _, c := range []struct {
		name  string
		round func(n int, probe float64) Observation
		wait  int
	}{
		{"the line carried no more", func(n int, _ float64) Observation {
			return moving(n, 1, 400, time.Millisecond)
		}, 2 * every},
		{"a round over Bloat", func(n int, probe float64) Observation {
			if n == every/2 {
				return moving(n, 1, probe, 20*time.Millisecond)
			}

			return moving(n, 1, probe, time.Millisecond)
		}, 2 * every},
		{"nothing wanted it", func(n int, _ float64) Observation {
			return moving(n, 1, 5, time.Millisecond)
		}, every},
		{"the line carried no more, one round dipping", func(n int, _ float64) Observation {
			if n == every/2 {
				return moving(n, 1, 300, time.Millisecond)
			}

			return moving(n, 1, 400, time.Millisecond)
		}, 2 * every},
		{"the line carried a little less than it had", func(n int, _ float64) Observation {
			return moving(n, 1, 365, time.Millisecond)
		}, 2 * every},
		{"the rounds went blind", func(n int, probe float64) Observation {
			if n < every-2 {
				return probed(n, 1, probe, Sample{})
			}

			return moving(n, 1, probe, time.Millisecond)
		}, every},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			ctl := newController()
			ctl.Down.Rate, ctl.Down.Limit = 400, 400
			ctl.Step(moving(0, 1, 400, time.Millisecond))
			probe := ctl.Down.Rate

			for n := 1; n <= every; n++ {
				ctl.Step(c.round(n, probe))
			}

			if ctl.Down.Rate != 400 || ctl.Down.Limit != 400 {
				t.Fatalf("ProbeEvery after the probe the rate is %.2f and the line %.2f, want both 400: the "+
					"case this is about did not arise", ctl.Down.Rate, ctl.Down.Limit)
			}

			// THEN THE LINE, AND DEMAND FOR MORE: the next probe comes when its wait
			// is out.
			for n := every + 1; n <= every+3*every; n++ {
				ctl.Step(moving(n, 1, 400, time.Millisecond))

				if ctl.Down.Rate > 400 {
					if got := n - every; got != c.wait {
						t.Errorf("the next probe came %d rounds after the fall back, want %d", got, c.wait)
					}

					return
				}
			}

			t.Errorf("no probe came within %d rounds of the fall back", 3*every)
		})
	}
}

// A CUT WHILE A PROBE STANDS PAST THE LINE IS THAT PROBE REFUSED, ONCE: the
// rate falls back under the line at once, the line is not raised by what the
// probe moved past it, and once the climb is back at the line the next step
// past it waits twice ProbeEvery, where a probe the line had not refused would
// wait one.
func TestACutWhileAProbeStandsIsThatProbeRefused(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	every := int(p.ProbeEvery / Tick)

	c := newController()
	c.Down.Rate, c.Down.Limit = 400, 400
	c.Step(moving(0, 1, 400, time.Millisecond))
	if c.Down.Rate <= 400 {
		t.Fatalf("a clear round at the line probed nothing: %.2f", c.Down.Rate)
	}

	n := 1
	for ; n <= 3; n++ {
		c.Step(moving(n, 1, 408, 30*time.Millisecond))
	}

	if c.Cause == CauseNone {
		t.Fatal("a full queue under the probe did not cut it: the case this is about did not arise")
	}
	if c.Down.Rate > 400 || c.Down.Limit != 400 {
		t.Errorf("the cut left the rate at %.2f and the line at %.2f, want the rate under the 400 line, "+
			"which the 408 the probe moved does not raise", c.Down.Rate, c.Down.Limit)
	}

	// THE CLIMB BACK, AT THE LINE'S DEMAND, THEN THE NEXT STEP PAST IT.
	reached := -1
	for end := n + 30*every; n < end; n++ {
		c.Step(moving(n, 1, min(c.Down.Rate, 400), time.Millisecond))

		if reached < 0 && c.Down.Rate == 400 {
			reached = n
		}

		if c.Down.Rate > 400 {
			if reached < 0 {
				t.Fatalf("round %d probed past the line before the climb reached it", n)
			}

			if got := n - reached; got != 2*every {
				t.Errorf("the next step past the line came %d rounds after the climb reached it, want %d",
					got, 2*every)
			}

			return
		}
	}

	t.Errorf("no step past the line came within %d rounds of the cut (reached the line at %d)", 30*every,
		reached)
}

// THREE QUARTERS OF A PROBE'S COUNTABLE ROUNDS MUST WANT THE LINE: twelve of
// the sixteen past its raise's lag carry a probe the line carried whole; eleven
// say too little, and it falls back with its line as it was.
func TestAProbeNeedsThreeQuartersOfItsRounds(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	every := int(p.ProbeEvery / Tick)

	for _, c := range []struct {
		counted int
		carried bool
	}{{12, true}, {11, false}} {
		ctl := newController()
		ctl.Down.Rate, ctl.Down.Limit = 400, 400
		ctl.Step(moving(0, 1, 400, time.Millisecond))
		probe := ctl.Down.Rate

		// BLIND UNTIL THE LAST counted ROUNDS BEFORE THE DECISION AT ROUND every.
		for n := 1; n <= every; n++ {
			if n <= every-c.counted {
				ctl.Step(probed(n, 1, probe, Sample{}))
			} else {
				ctl.Step(moving(n, 1, probe, time.Millisecond))
			}
		}

		if carried := ctl.Down.Limit == probe; carried != c.carried || !carried && ctl.Down.Rate != 400 {
			t.Errorf("%d counted rounds left the line at %.2f and the rate at %.2f, want carried %v",
				c.counted, ctl.Down.Limit, ctl.Down.Rate, c.carried)
		}
	}
}

// A REFUSAL STANDS THROUGH THE REST OF ITS EPISODE: a second cut in the episode
// a probe's cut opened, and a cut a round after a probe fell back, whose windows
// still hold its rounds, each leave the refusal counted, and the next step past
// the line, once the climb is back at it, waits twice ProbeEvery.
func TestARefusalStandsThroughTheRestOfItsEpisode(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	every := int(p.ProbeEvery / Tick)

	// nextPast climbs c back to its line at the line's demand from round n and
	// says how many rounds after reaching it the next step past it came.
	nextPast := func(t *testing.T, c *Controller, n int) int {
		t.Helper()

		line, reached := c.Down.Limit, -1
		for end := n + 40*every; n < end; n++ {
			c.Step(moving(n, 1, min(c.Down.Rate, line), time.Millisecond))

			if reached < 0 && c.Down.Rate == line {
				reached = n
			}

			if c.Down.Rate > line {
				if reached < 0 {
					t.Fatalf("round %d probed past the line before the climb reached it", n)
				}

				return n - reached
			}
		}

		t.Fatalf("no step past the line came within %d rounds", 40*every)

		return 0
	}

	cuts := func(t *testing.T, c *Controller, n int) int {
		t.Helper()

		for end := n + 3; n < end; n++ {
			c.Step(moving(n, 1, c.Down.Rate, 30*time.Millisecond))
		}

		if c.Cause == CauseNone {
			t.Fatal("three delayed rounds cut nothing: the case this is about did not arise")
		}

		return n
	}

	t.Run("a second cut in the episode", func(t *testing.T) {
		t.Parallel()

		c := newController()
		c.Down.Rate, c.Down.Limit = 400, 400
		c.Step(moving(0, 1, 400, time.Millisecond))

		n := cuts(t, c, 1)
		// THE QUEUE STAYS, AND ONCE THE COOLDOWN IS OUT THE NEXT CUT COMES.
		first := c.Down.Rate
		for end := n + 4*int(p.Cooldown/Tick); n < end && c.Down.Rate == first; n++ {
			c.Step(moving(n, 1, c.Down.Rate, 30*time.Millisecond))
		}

		if c.Down.Rate >= first {
			t.Fatalf("the queue staying cut nothing more (%.2f): the case this is about did not arise", first)
		}

		if got := nextPast(t, c, n); got != 2*every {
			t.Errorf("the next step past the line came %d rounds after the climb reached it, want %d", got,
				2*every)
		}
	})

	t.Run("a cut a round after a probe fell back", func(t *testing.T) {
		t.Parallel()

		c := newController()
		c.Down.Rate, c.Down.Limit = 400, 400

		n := 0
		for ; n <= every; n++ {
			c.Step(moving(n, 1, 400, time.Millisecond))
		}

		if c.Down.Rate != 400 {
			t.Fatalf("the probe did not fall back: %.2f", c.Down.Rate)
		}

		n = cuts(t, c, n)
		if got := nextPast(t, c, n); got != 2*every {
			t.Errorf("the next step past the line came %d rounds after the climb reached it, want %d", got,
				2*every)
		}
	})
}

// A ROUND MOST REFLECTORS WENT UNANSWERED IN IS A COULD-NOT-TELL, NEVER A
// REFUSAL OF ITS OWN, AND WHAT IT DID MEASURE STILL COUNTS: a probe the line
// carried whole through such a round is carried, and one whose such round
// moved only the line is refused by that throughput, as any round's would.
func TestARoundThatMeasuredNoDelayRefusesNothingButCounts(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	every := int(p.ProbeEvery / Tick)

	for _, c := range []struct {
		name    string
		lost    float64
		carried bool
	}{
		{"carrying the probe", 0, true},
		{"moving only the line", 400, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			ctl := newController()
			ctl.Down.Rate, ctl.Down.Limit = 400, 400
			ctl.Step(moving(0, 1, 400, time.Millisecond))
			probe := ctl.Down.Rate

			lost := c.lost
			if lost == 0 {
				lost = probe
			}

			for n := 1; n <= every; n++ {
				if n == every/2 {
					ctl.Step(probed(n, 1, lost, of3(0, false, "a", "b")))

					continue
				}

				ctl.Step(moving(n, 1, probe, time.Millisecond))
			}

			want := 400.0
			if c.carried {
				want = probe
			}

			if ctl.Down.Limit != want || ctl.Down.Rate != want {
				t.Errorf("the probe left the line at %.2f and the rate at %.2f, want both %.2f", ctl.Down.Limit,
					ctl.Down.Rate, want)
			}
		})
	}
}

// ONCE FOUND, A CUT ONLY EVER LOWERS THE LINE: a probe refused by delayed rounds
// falls back, and the cut a round later, taken on the same queue, finds the
// probe's traffic still in its window, which is not the line.
func TestACutNeverRaisesALineFound(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	every := int(p.ProbeEvery / Tick)

	c := newController()
	c.Down.Rate, c.Down.Limit = 400, 400
	c.Step(moving(0, 1, 400, time.Millisecond))
	probe := c.Down.Rate

	for n := 1; n <= every+1; n++ {
		delay := time.Millisecond
		if n >= every-1 {
			delay = 30 * time.Millisecond
		}

		c.Step(moving(n, 1, probe, delay))

		if n == every && c.Down.Rate != 400 {
			t.Fatalf("the probe refused by delayed rounds stands at %.2f, want fallen back to 400: the case this "+
				"is about did not arise", c.Down.Rate)
		}
	}

	if c.Cause == CauseNone {
		t.Fatal("the third delayed round cut nothing: the case this is about did not arise")
	}
	if c.Down.Limit != 400 {
		t.Errorf("the cut a round after the probe fell back took the line from 400 to %.2f", c.Down.Limit)
	}
}
