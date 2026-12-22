package uplink

import (
	"maps"
	"testing"
	"time"
)

// drivePath steps c through rounds from..to with the reflectors at 7, 9 and 12 ms and the
// gateway at 10, each raised by what the two say, and the host moving mbit down; and
// counts the download's cuts.
func drivePath(c *Controller, delays, gateways *Delays, from, to int, mbit float64,
	path, gateway time.Duration) int {
	const ms = time.Millisecond

	cuts := 0

	for n := from; n < to; n++ {
		o := probed(n, 1, mbit, delays.Observe([]string{"a", "b", "c"}, map[string]time.Duration{
			"a": 7*ms + path, "b": 9*ms + path, "c": 12*ms + path}))
		o.Gateway = gateways.Observe([]string{"gw"}, map[string]time.Duration{"gw": 10*ms + gateway})

		before := c.Down.Rate
		c.Step(o)

		if c.Down.Rate < before {
			cuts++
		}
	}

	return cuts
}

// A CUT THAT CHANGED NOTHING IS NOT CREDITED BY A QUIET SPELL. The path grows and stays:
// one cut under a burst, a spell with the host quiet, and more bursts. The baselines rise
// through the spell, so the same round trip reads lower against them than at the cut; read
// so, the cut had helped and the count began again, once for every spell.
func TestAQuietSpellDoesNotCreditACutThatChangedNothing(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for name, c := range map[string]struct {
		path, gateway time.Duration
		quiet         int
	}{
		"a longer path":     {40 * ms, 0, 150},
		"a stalled gateway": {0, 80 * ms, 300},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctl := newController()
			delays, gateways := &Delays{}, &Delays{}
			n := 20
			drivePath(ctl, delays, gateways, 0, n, 300, 0, 0)

			cuts := 0
			for range 4 {
				// ONE CUT A BURST: a burst is over before the cooldown is.
				cuts += drivePath(ctl, delays, gateways, n, n+4, 300, c.path, c.gateway)
				n += 4
				drivePath(ctl, delays, gateways, n, n+c.quiet, 1, c.path, c.gateway)
				n += c.quiet
			}

			if cuts != ctl.Params.Futile {
				t.Errorf("a delay no cut changed drew %d cuts over four bursts; want %d, then the latch",
					cuts, ctl.Params.Futile)
			}
		})
	}
}

// AND ONE THAT SHORTENED THE QUEUE STILL IS, on the round trips as on the rises.
func TestACutThatShortenedTheRoundTripIsCredited(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for name, c := range map[string]struct{ path, gateway, pathAfter, gatewayAfter time.Duration }{
		"the reflectors": {40 * ms, 0, 30 * ms, 0},
		"the gateway":    {0, 80 * ms, 0, 60 * ms},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctl := newController()
			delays, gateways := &Delays{}, &Delays{}
			drivePath(ctl, delays, gateways, 0, 20, 300, 0, 0)

			if cuts := drivePath(ctl, delays, gateways, 20, 24, 300, c.path, c.gateway); cuts != 1 {
				t.Fatalf("the first burst took %d cuts, want 1", cuts)
			}

			ctl.Down.futile = 1
			if cuts := drivePath(ctl, delays, gateways, 24, 34, 300, c.pathAfter, c.gatewayAfter); cuts != 1 {
				t.Fatalf("the queue still there took %d cuts, want 1", cuts)
			}

			// AND THE NEXT IS JUDGED BY THAT ONE, NOT BY THE FIRST: nothing has changed
			// since it, so one more is taken and the latch holds.
			if cuts := drivePath(ctl, delays, gateways, 34, 60, 300, c.pathAfter, c.gatewayAfter); cuts != 1 {
				t.Errorf("a queue unchanged since the last cut took %d more, want 1 and then the latch", cuts)
			}
		})
	}
}

// WHAT ONE REFLECTOR DOES DECIDES NOTHING: a cut is judged by the majority a delay is
// declared by, against the baselines of the cut, however long ago it was and whichever
// reflectors answer now.
func TestACutIsJudgedByMostReflectorsAgainstItsOwnBaselines(t *testing.T) {
	t.Parallel()

	const (
		ms   = time.Millisecond
		lost = time.Duration(-1)
	)

	names := []string{"a", "b", "c"}
	idle := []time.Duration{7 * ms, 9 * ms, 12 * ms}

	for name, c := range map[string]struct {
		cut, now [3]time.Duration
		// held is how far every reflector stands above its idle in the minute between.
		held time.Duration
		want bool
	}{
		"it worked, one low at the cut and another lost now": {
			[3]time.Duration{40 * ms, 40 * ms, 18 * ms}, [3]time.Duration{lost, 25 * ms, 25 * ms}, 0, true},
		"it worked, one low at the cut and another high now": {
			[3]time.Duration{40 * ms, 40 * ms, 18 * ms}, [3]time.Duration{25 * ms, 60 * ms, 25 * ms}, 0, true},
		"it did nothing, one high at the cut": {
			[3]time.Duration{60 * ms, 20 * ms, 20 * ms}, [3]time.Duration{20 * ms, 20 * ms, 18 * ms}, 0, false},
		"it did nothing, and a different two answer": {
			[3]time.Duration{20 * ms, 20 * ms, lost}, [3]time.Duration{lost, 20 * ms, 20 * ms}, 20 * ms, false},
		"it did nothing, and the path grew since": {
			[3]time.Duration{20 * ms, 20 * ms, 20 * ms}, [3]time.Duration{21 * ms, 21 * ms, 21 * ms}, 20 * ms, false},
		"it worked, a minute ago": {
			[3]time.Duration{20 * ms, 20 * ms, 20 * ms}, [3]time.Duration{17 * ms, 17 * ms, 17 * ms}, 20 * ms, true},
	} {
		var delays Delays

		observe := func(rises [3]time.Duration) Sample {
			answered := map[string]time.Duration{}
			for i, r := range rises {
				if r != lost {
					answered[names[i]] = idle[i] + r
				}
			}

			return delays.Observe(names, answered)
		}

		observe([3]time.Duration{})

		then := observe(c.cut)
		if !then.DelayKnown {
			t.Fatalf("%s: the cut's round measured no delay", name)
		}

		d := &Direction{cutReflectors: measured{then.Delay, true}, cutBaselines: then.Baselines}

		for range 120 {
			observe([3]time.Duration{c.held, c.held, c.held})
		}

		shortened, judged := helped(d, verdict{}, probed(0, 0, 0, observe(c.now)))
		if shortened != c.want || !judged {
			t.Errorf("%s: helped %t, judged %t; want %t, true", name, shortened, judged, c.want)
		}
	}
}

// A REFLECTOR FIRST HEARD FROM SINCE THE CUT is judged by the baseline it has: of three,
// one unchanged and one much nearer, the new one decides.
func TestAReflectorNewSinceTheCutIsJudgedByItsOwnBaseline(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for name, c := range map[string]struct {
		rise time.Duration
		want bool
	}{
		"it says the delay halved":  {10 * ms, true},
		"it says nothing shortened": {20 * ms, false},
	} {
		var delays Delays

		delays.Observe([]string{"a", "b"}, map[string]time.Duration{"a": 7 * ms, "b": 9 * ms})
		then := delays.Observe([]string{"a", "b"}, map[string]time.Duration{"a": 27 * ms, "b": 29 * ms})
		d := &Direction{cutReflectors: measured{then.Delay, then.DelayKnown}, cutBaselines: then.Baselines}

		asked := []string{"a", "b", "c"}
		delays.Observe(asked, map[string]time.Duration{"a": 27 * ms, "b": 29 * ms, "c": 12 * ms})
		now := delays.Observe(asked, map[string]time.Duration{"a": 27 * ms, "b": 14 * ms, "c": 12*ms + c.rise})

		if shortened, judged := helped(d, verdict{}, probed(0, 0, 0, now)); shortened != c.want || !judged {
			t.Errorf("%s: helped %t, judged %t; want %t, true", name, shortened, judged, c.want)
		}
	}
}

// EACH CUT IS JUDGED AGAINST THE BASELINES OF THE ONE BEFORE IT, its delay's own: the
// second is taken after a quiet spell that lifted them, so the first's would read the
// third as if nothing had fallen since.
func TestEachCutIsJudgedAgainstTheBaselinesOfTheOneBeforeIt(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	ctl := newController()
	delays, gateways := &Delays{}, &Delays{}
	drivePath(ctl, delays, gateways, 0, 20, 300, 0, 0)

	n := 20

	for i, path := range []time.Duration{40 * ms, 30 * ms, 26 * ms} {
		if cuts := drivePath(ctl, delays, gateways, n, n+4, 300, path, 0); cuts != 1 {
			t.Fatalf("burst %d took %d cuts, want 1", i+1, cuts)
		}

		if ctl.Down.futile != 0 {
			t.Fatalf("at burst %d, a cut that shortened the queue was counted futile", i+1)
		}

		drivePath(ctl, delays, gateways, n+4, n+154, 1, path, 0)
		n += 154
	}
}

// THE GATEWAY'S PAIR IS JUDGED BY ITS ROUND TRIPS, though its baseline fell between the
// cut and now, or between the two readings of the pair.
func TestAGatewaysCutIsJudgedThoughItsBaselineFell(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for name, c := range map[string]struct {
		cut  time.Duration
		then []time.Duration
		want bool
	}{
		"the stall never changed": {30 * ms, []time.Duration{30 * ms, 5 * ms, 30 * ms}, false},
		"a quiet pair, still as long but for its last reply": {
			28 * ms, []time.Duration{25 * ms, 5 * ms}, false},
		"the stall shortened": {90 * ms, []time.Duration{5 * ms, 72 * ms, 72 * ms}, true},
	} {
		ctl, gateways := newController(), &Delays{}
		n := 0

		// read is one round of the gateway alone, the host moving nothing.
		read := func(rtt time.Duration) (Observation, gatewayRound) {
			o := moving(n, 0, 0, 0)
			o.Gateway = gateways.Observe([]string{"gw"}, map[string]time.Duration{"gw": rtt})
			n++

			before := *ctl
			before.round++
			g := before.readGateway(o)

			ctl.Step(o)

			return o, g
		}

		read(10 * ms)
		read(c.cut)

		_, g := read(c.cut)
		if !g.confirmed {
			t.Fatalf("%s: two high readings confirmed no stall", name)
		}

		d := &Direction{cutGateway: measured{g.rise, true}, cutGatewayBase: g.roundTrip - g.rise}

		var o Observation
		for _, rtt := range c.then {
			o, g = read(rtt)
		}

		if shortened, judged := helped(d, verdict{gateway: g}, o); shortened != c.want || !judged {
			t.Errorf("%s: helped %t, judged %t; want %t, true", name, shortened, judged, c.want)
		}
	}
}

// A ROUND TRIP IS KEPT AS IT CAME, and only a counted reflector's; the baseline is the
// one it was judged against, kept for a reflector that did not answer too.
func TestASampleKeepsWhatItsDelayWasReadFrom(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	var delays Delays

	asked := []string{"a", "b"}

	first := delays.Observe(asked, map[string]time.Duration{"a": 7 * ms, "b": 9 * ms})
	if len(first.RoundTrips) != 0 || len(first.Baselines) != 0 {
		t.Errorf("a first answer, which is counted for nothing, kept %v against %v",
			first.RoundTrips, first.Baselines)
	}

	second := delays.Observe(asked, map[string]time.Duration{"a": 27 * ms})
	if !maps.Equal(second.RoundTrips, map[string]time.Duration{"a": 27 * ms}) ||
		!maps.Equal(second.Baselines, map[string]time.Duration{"a": 7 * ms, "b": 9 * ms}) {
		t.Errorf("kept %v against %v", second.RoundTrips, second.Baselines)
	}
}
