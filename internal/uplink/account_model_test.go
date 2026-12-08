package uplink

import (
	"math/rand/v2"
	"testing"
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
	before.Correlation, before.Persist = 0, 0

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

	if after := runs["after"].lossCuts; after*10 > runs["before"].lossCuts {
		t.Errorf("with the accounts the shaper still cut %d times on loss for the line's own blips, against %d; "+
			"want under a tenth", after, runs["before"].lossCuts)
	}

	if limits["after"] < 64 {
		t.Errorf("the line was found at %.1f after the blips, want it no lower than the 64 it started at",
			limits["after"])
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
	before.Correlation, before.Persist = 0, 0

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
	if share := after.busyOverrunShare(); share > 0.1 || share > runs["before"].busyOverrunShare()+0.01 {
		t.Errorf("with the accounts the download overran the line in %.2f%% of its busy rounds, against %.2f%%; "+
			"want at most 10%% and within a point", 100*share, 100*runs["before"].busyOverrunShare())
	}

	if share := after.carriedShare(); share < 0.8 {
		t.Errorf("with the accounts the host carried %.1f%% of what it wanted of the line, want at least 80%%",
			100*share)
	}
}
