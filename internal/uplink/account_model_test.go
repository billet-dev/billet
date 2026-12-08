package uplink

import (
	"math/rand/v2"
	"testing"
	"time"
)

// THE LINE'S OWN BLIPS ARE NOT CUT FOR ONCE THE QUIET ROUNDS SHOW THEM, in the
// package's line model (a model, not a measurement): a download that wants 70
// Mbit/s for ten minutes and 2 for the next, under a line found at 64 on a line
// that carries 190, meets a one-second loss across the reflectors about every
// three minutes whatever it moves, as the reference site's provider showed. The
// shaper as it was cuts for every one the download meets while it fills its
// line, and each cut finds the line lower; with the accounts, once half an
// hour of quiet rounds has shown the blips as often, they are withheld and the
// line is left where it was found.
func TestTheLinesOwnBlipsAreNotCutForOnceTheQuietRoundsShowThem(t *testing.T) {
	t.Parallel()

	before := DefaultParams()
	before.Correlation = 0

	runs := map[string]simRun{}
	limits := map[string]float64{}

	for name, p := range map[string]Params{"before": before, "after": DefaultParams()} {
		line := &simLine{capacity: steady(190), drops: true, dropShare: 0.1, quietShare: 0.002,
			blip: 1.0 / float64(3*minute), blipShare: 0.8, rng: rand.New(rand.NewPCG(3, 4)),
			demand: func(n int) float64 {
				if n/(10*minute)%2 == 0 {
					return 70
				}

				return 2
			}}
		ctl := newRunController(1000, Options{Params: p})
		ctl.Down.Rate, ctl.Down.Limit = 0.9*64, 64

		runs[name] = line.drive(ctl, &Delays{}, 0, 6*60*minute, 60*minute)
		limits[name] = ctl.Down.Limit

		t.Logf("%s: %d loss cuts and %d delay cuts in hours 1 to 6, %d rounds withheld, the line at %.1f, "+
			"the loss %v", name, runs[name].lossCuts, runs[name].delayCuts, runs[name].withheld, ctl.Down.Limit,
			whose("down_loss", p, ctl.Down.loss))
	}

	if runs["before"].lossCuts < 20 {
		t.Fatalf("the shaper as it was cut %d times on loss for the line's own blips; the model should show "+
			"what is being withheld", runs["before"].lossCuts)
	}

	// UNDER HALF, NOT NONE: until the quiet rounds have shown ten losses the
	// shaper cannot tell and cuts, and a blip whose lost probes stretch past a
	// second lasts longer than a blip and is cut for whatever the account says
	// (Params.Blip). In this model that left 18 of 54 (2026-12-08).
	if after := runs["after"].lossCuts; after*2 > runs["before"].lossCuts {
		t.Errorf("with the accounts the shaper still cut %d times on loss for the line's own blips, against %d; "+
			"want under half", after, runs["before"].lossCuts)
	}

	if runs["after"].withheld == 0 {
		t.Error("with the accounts no round was withheld, so nothing above is the gate's doing")
	}

	// AND THE LINE IS LEFT WHERE IT WAS FOUND, no lower than the shaper's as it was.
	if limits["after"] < limits["before"] {
		t.Errorf("the line ended at %.1f with the accounts, under the %.1f it ended at without them",
			limits["after"], limits["before"])
	}
}

// AN OVERRUN OF A LINE THAT DROPS IS STILL FOUND AND HELD BESIDE THE LINE'S OWN
// BLIPS, in the same model: a download that wants all it can for ten minutes and
// 2 Mbit/s for the next, on a 500 Mbit/s line that drops what overruns it and
// blips on its own about every three minutes. After the first hour, the
// overrun and the share carried are held to the bounds the model holds a
// shaper without the accounts to, and to within a point of what it does.
func TestAnOverrunIsStillCutBesideTheLinesOwnBlips(t *testing.T) {
	t.Parallel()

	before := DefaultParams()
	before.Correlation = 0

	runs := map[string]simRun{}

	for name, p := range map[string]Params{"before": before, "after": DefaultParams()} {
		line := &simLine{capacity: steady(500), drops: true, dropShare: 0.1, quietShare: 0.002,
			blip: 1.0 / float64(3*minute), blipShare: 0.8, rng: rand.New(rand.NewPCG(5, 6)),
			demand: func(n int) float64 {
				if n/(10*minute)%2 == 0 {
					return 1000
				}

				return 2
			}}
		ctl := newRunController(1000, Options{Params: p})

		run := line.drive(ctl, &Delays{}, 0, 4*60*minute, 60*minute)
		runs[name] = run

		t.Logf("%s: overran %.2f%% of the busy rounds, carried %.1f%%, %d loss cuts, %d delay cuts, "+
			"%d rounds withheld, the line found at %.1f, the loss %v", name, 100*run.busyOverrunShare(),
			100*run.carriedShare(), run.lossCuts, run.delayCuts, run.withheld, ctl.Down.Limit,
			whose("down_loss", p, ctl.Down.loss))
	}

	after := runs["after"]
	if after.withheld == 0 {
		t.Error("with the accounts no round was withheld, so the bounds below say nothing of the gate")
	}

	if share := after.busyOverrunShare(); share > 0.1 || share > runs["before"].busyOverrunShare()+0.01 {
		t.Errorf("with the accounts the download overran the line in %.2f%% of its busy rounds, against %.2f%%; "+
			"want at most 10%% and within a point", 100*share, 100*runs["before"].busyOverrunShare())
	}

	if share := after.carriedShare(); share < 0.8 {
		t.Errorf("with the accounts the host carried %.1f%% of what it wanted of the line, want at least 80%%",
			100*share)
	}
}

// A LINE THAT SHRINKS UNDER THE ONE FOUND IS CUT TO AT ONCE, WHATEVER THE
// ACCOUNTS SAY, in the same model: a download that wants all it can holds a
// line found at 500 Mbit/s with accounts that call every loss the line's own,
// and the line drops to 300 (as a neighbour taking 200 of it would) or to 475.
// Withheld for longer than a blip, the overrun would last as long as the
// traffic; it is cut within seconds, and the ten minutes after overrun it no
// more than the model's bound.
func TestALineThatShrinksUnderTheOneFoundIsCutTo(t *testing.T) {
	t.Parallel()

	for _, to := range []float64{300, 475} {
		shrinkAt := 10 * minute
		line := &simLine{drops: true, dropShare: 0.1, quietShare: 0.002,
			blip: 1.0 / float64(3*minute), blipShare: 0.8, rng: rand.New(rand.NewPCG(7, 8)),
			capacity: func(n int) float64 {
				if n < shrinkAt {
					return 500
				}

				return to
			}}
		ctl := newRunController(1000, Options{Params: DefaultParams()})
		ctl.Down.Rate, ctl.Down.Limit = 450, 500
		ctl.Down.loss = account{Quiet: 40000, QuietHits: 400, Busy: 40000, BusyHits: 400, Probing: 40000,
			ProbingHits: 400}
		ctl.Down.delay = ctl.Down.loss

		delays := &Delays{}
		line.drive(ctl, delays, 0, shrinkAt, 0)

		cutAt := -1
		for n := shrinkAt; n < shrinkAt+2*minute && cutAt < 0; n++ {
			line.drive(ctl, delays, n, n+1, n)

			if ctl.Down.Rate <= to && ctl.Down.Limit <= to {
				cutAt = n - shrinkAt
			}
		}

		after := line.drive(ctl, delays, shrinkAt+2*minute, shrinkAt+12*minute, shrinkAt+2*minute)

		t.Logf("a line shrunk from 500 to %.0f: under it in %v, then overran %.2f%% of busy rounds, carried "+
			"%.1f%%, the line found at %.1f", to, time.Duration(cutAt)*Tick, 100*after.busyOverrunShare(),
			100*after.carriedShare(), ctl.Down.Limit)

		// WITHIN TEN SECONDS: a cut needs the loss to last past a blip and the rule's
		// own rounds. Both took 3.5 s in this model (2026-12-08).
		if within := 10 * time.Second; cutAt < 0 || time.Duration(cutAt)*Tick > within {
			t.Errorf("a line shrunk from 500 to %.0f under accounts calling its loss the line's own was not cut "+
				"under within %v (after %v)", to, within, time.Duration(cutAt)*Tick)
		}

		if share := after.busyOverrunShare(); share > 0.1 {
			t.Errorf("after shrinking to %.0f the line was overrun in %.2f%% of the busy rounds, want at most 10%%",
				to, 100*share)
		}
	}
}

// AN OVERRUN THAT LOSES IN SHORT BURSTS IS CUT FOR, each burst as short as a
// blip: a download held at a line found at 500 with accounts that call every
// loss the line's own, on a line that shrank to 300, loses everything for one
// second in every four while it overruns, as a sawtooth into a gateway that
// drops would. Withheld burst by burst, it would overrun the line for minutes;
// the second burst, within Recur of the first, is cut for.
func TestAnOverrunInShortBurstsIsCutFor(t *testing.T) {
	t.Parallel()

	ctl := newRunController(1000, Options{Params: DefaultParams()})
	ctl.Down.Rate, ctl.Down.Limit = 450, 500
	ctl.Down.loss = account{Quiet: 40000, QuietHits: 400, Busy: 40000, BusyHits: 400, Probing: 40000,
		ProbingHits: 400}

	delays := &Delays{}
	reflectors := []string{"a", "b", "c"}
	idle := map[string]time.Duration{"a": 7 * time.Millisecond, "b": 9 * time.Millisecond, "c": 12 * time.Millisecond}

	cutAt := -1
	for n := 0; n < 2*minute && cutAt < 0; n++ {
		answered := map[string]time.Duration{}
		burst := ctl.Down.Rate > 300 && n%8 < 2

		for _, r := range reflectors {
			if !burst {
				answered[r] = idle[r]
			}
		}

		if ctl.Step(probed(n, 1, min(ctl.Down.Rate, 300), delays.Observe(reflectors, answered))) &&
			ctl.Cause != CauseNone {
			cutAt = n
		}
	}

	if cutAt < 0 || time.Duration(cutAt)*Tick > 10*time.Second {
		t.Errorf("an overrun losing one second in four under accounts calling loss the line's own was cut at "+
			"round %d, want within ten seconds", cutAt)
	}
}
