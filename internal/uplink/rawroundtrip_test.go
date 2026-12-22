package uplink

import (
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
				// THREE ROUNDS FILL THE WINDOW and take one cut; the next needs the
				// cooldown too, so a burst this short takes one.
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

			if ctl.Down.futile != 0 {
				t.Errorf("a cut that shortened the queue was counted futile (%d)", ctl.Down.futile)
			}
		})
	}
}

// THE FALL IS MOST OF THE SAME REFLECTORS', so one answering for another, nearer or
// farther, is no change in the line, and too few of the same ones say nothing.
func TestTheFallIsMostOfTheSameReflectors(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	then := map[string]time.Duration{"a": 27 * ms, "b": 29 * ms, "c": 32 * ms}

	for name, c := range map[string]struct {
		then, now map[string]time.Duration
		by        time.Duration
		ok        bool
	}{
		"two of three fell":     {then, map[string]time.Duration{"a": 17 * ms, "b": 21 * ms, "c": 32 * ms}, 8 * ms, true},
		"one of three fell":     {then, map[string]time.Duration{"a": 7 * ms, "b": 29 * ms, "c": 32 * ms}, 0, true},
		"the farthest is gone":  {then, map[string]time.Duration{"a": 27 * ms, "b": 29 * ms}, 0, true},
		"one of two left fell":  {then, map[string]time.Duration{"a": 7 * ms, "b": 29 * ms}, 0, true},
		"it grew":               {then, map[string]time.Duration{"a": 30 * ms, "b": 33 * ms, "c": 36 * ms}, -4 * ms, true},
		"one is left":           {then, map[string]time.Duration{"a": 7 * ms}, 0, false},
		"others answer instead": {then, map[string]time.Duration{"d": 7 * ms, "e": 7 * ms}, 0, false},
		"nothing was kept":      {nil, then, 0, false},
	} {
		if by, ok := fell(c.then, c.now); by != c.by || ok != c.ok {
			t.Errorf("%s: fell %s, %t; want %s, %t", name, by, ok, c.by, c.ok)
		}
	}
}
