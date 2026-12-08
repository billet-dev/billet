package uplink

import (
	"encoding/json"
	"log/slog"
	"math"
	"testing"
	"time"
)

// A LOSS THE LINE SHOWS AS OFTEN WHILE THE HOST IS QUIET IS NOT CUT FOR, once
// the quiet rounds say so, judged against rounds like the one it came in: a
// download at its found line, or probing past it, meets a loss across the
// reflectors in two rounds, which cuts it to DeepCut when the loss is the
// host's in rounds like that or when too few were counted to tell, and is
// withheld, the rate and the line left alone, when the quiet rounds lost probes
// as often.
func TestALossTheLineShowsWhileQuietIsNotCutFor(t *testing.T) {
	t.Parallel()

	line := account{Quiet: 4000, QuietHits: 12, Filling: 4000, FillingHits: 12, Probing: 4000, ProbingHits: 12}

	for name, c := range map[string]struct {
		rate float64
		loss account
		cut  bool
	}{
		"at the line, as often while quiet": {80, line, false},
		"at the line, four times as often": {80, account{Quiet: 4000, QuietHits: 12, Filling: 4000,
			FillingHits: 48}, true},
		"at the line, too few quiet rounds": {80, account{Quiet: 100, QuietHits: 12, Filling: 4000,
			FillingHits: 12}, true},
		"at the line, too few quiet losses": {80, account{Quiet: 4000, QuietHits: 2, Filling: 4000,
			FillingHits: 2}, true},
		"at the line, nothing counted":  {80, account{}, true},
		"probing, as often while quiet": {82, line, false},
		"probing, no probe counted":     {82, account{Quiet: 4000, QuietHits: 12, Filling: 4000, FillingHits: 12}, true},
		"probing, four times as often":  {82, account{Quiet: 4000, QuietHits: 12, Probing: 400, ProbingHits: 5}, true},
		"probing, as often at the line": {82, account{Quiet: 4000, QuietHits: 12, Filling: 4000, FillingHits: 12, Probing: 400, ProbingHits: 5}, true},
		"at the line, as often probing": {80, account{Quiet: 4000, QuietHits: 12, Filling: 4000, FillingHits: 12, Probing: 400, ProbingHits: 5}, false},
	} {
		ctl := newController()
		ctl.Down.Rate, ctl.Down.Limit, ctl.Down.loss = c.rate, 80, c.loss
		// NO PROBE STARTS IN THESE ROUNDS: the last raise was just now.
		ctl.Down.lastRaise = at(0)

		ctl.Step(probed(0, 5, 76, of3(time.Millisecond, true)))
		rate := ctl.Down.Rate
		ctl.Step(probed(1, 5, 76, of3(0, false, "a", "b")))
		changed := ctl.Step(probed(2, 5, 76, of3(0, false, "a", "b")))

		switch {
		case c.cut && (!changed || ctl.Cause != CauseLoss || ctl.Down.Rate != 76*ctl.Params.DeepCut):
			t.Errorf("%s: a loss across the reflectors left the download at %.1f (cause %v), want a loss cut to %.1f",
				name, ctl.Down.Rate, ctl.Cause, 76*ctl.Params.DeepCut)
		case !c.cut && (changed || ctl.Down.Rate != rate || ctl.Down.Limit != 80 || ctl.Withheld != CauseLoss):
			t.Errorf("%s: the line's own loss moved the download to %.1f and its line to %.1f (withheld %v), "+
				"want them at %.1f and 80 and the cut withheld on loss", name, ctl.Down.Rate, ctl.Down.Limit,
				ctl.Withheld, rate)
		}
	}
}

// A DELAY THAT DOES NOT HOLD PERSIST IS NOT CUT FOR: with Persist at a second
// and a half, three delayed rounds in a row are a full window, but they span
// one second; a fourth makes the delay hold a second and a half, and is cut
// for.
func TestADelayThatDoesNotHoldIsNotCutFor(t *testing.T) {
	t.Parallel()

	c := atLine(400)
	c.Params.Persist = 1500 * time.Millisecond

	for n := range 3 {
		if c.Step(moving(n, 5, 400, 40*time.Millisecond)) {
			t.Fatalf("round %d: a delay over %v cut the download to %.1f, want it withheld until it held %v",
				n, time.Duration(n)*Tick, c.Down.Rate, c.Params.Persist)
		}
	}

	if c.Withheld != CauseDelay {
		t.Fatalf("the third delayed round, a full window, withheld %v, want delay", c.Withheld)
	}

	if !c.Step(moving(3, 5, 400, 40*time.Millisecond)) || c.Cause != CauseDelay {
		t.Fatalf("a delay held over four rounds left the download at %.1f (cause %v), want a delay cut",
			c.Down.Rate, c.Cause)
	}
}

// AN ACCOUNT COUNTS ITS BANDS AND FORGETS AT ITS HALF-LIFE: a round is quiet
// under a tenth of the line, filling at nine tenths of it or more, and counted
// in neither between; and every count halves over AccountHalfLife of rounds.
func TestAnAccountCountsItsBandsAndHalvesAtItsHalfLife(t *testing.T) {
	t.Parallel()

	c := newController()

	for _, b := range []struct {
		rate, limit, moving float64
		want                band
	}{
		{80, 80, 5, bandQuiet}, {80, 80, 9.9, bandQuiet}, {80, 80, 40, bandNone}, {80, 80, 72, bandFilling},
		{100, 80, 72, bandProbing}, {100, 80, 71, bandNone}, {100, 0, 90, bandProbing}, {100, 0, 89, bandNone},
	} {
		d := &Direction{Rate: b.rate, Limit: b.limit}
		if got := c.bandOf(d, b.moving); got != b.want {
			t.Errorf("moving %.1f under a rate of %.0f and a line of %.0f is band %d, want %d", b.moving, b.rate,
				b.limit, got, b.want)
		}
	}

	p := c.Params

	var a account
	a = a.counted(p, bandQuiet, true)
	a = a.counted(p, bandFilling, false)
	a = a.counted(p, bandProbing, true)
	a = a.counted(p, bandNone, true)

	if a.Quiet == 0 || a.QuietHits == 0 || a.Filling == 0 || a.FillingHits != 0 || a.Probing == 0 ||
		a.ProbingHits == 0 || a.QuietHits > 1 || a.ProbingHits > 1 {
		t.Fatalf("one quiet hit, one filling round, one probing hit and one round between counted %+v", a)
	}

	before := a.Quiet
	for range int(p.AccountHalfLife / Tick) {
		a = a.counted(p, bandNone, false)
	}

	if got := a.Quiet / before; math.Abs(got-0.5) > 0.001 {
		t.Errorf("a half-life of rounds left %.4f of the quiet count, want a half", got)
	}
}

// A RUN RESUMES THE ACCOUNTS AN EARLIER ONE RECORDED, in a record of the same
// format, and takes one it could not have written as nothing counted; a record
// from before them resumes with nothing counted too.
func TestARunResumesTheAccountsItRecorded(t *testing.T) {
	t.Parallel()

	d := Direction{Max: 1000, Rate: 80, Limit: 80,
		loss:  account{Quiet: 4000, QuietHits: 12, Filling: 3000, FillingHits: 9},
		delay: account{Quiet: 4000, QuietHits: 6, Filling: 3000, FillingHits: 30}}

	body, err := json.Marshal(learnedOf(d, 80))
	if err != nil {
		t.Fatal(err)
	}

	var r learnedRate
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatal(err)
	}

	resumed := Direction{Max: 1000}
	r.resume(&resumed, 0.9)

	if resumed.loss != d.loss || resumed.delay != d.delay {
		t.Errorf("a recorded loss %+v and delay %+v resumed as %+v and %+v", d.loss, d.delay, resumed.loss,
			resumed.delay)
	}

	for name, body := range map[string]string{
		"more hits than rounds": `{"max_mbit":1000,"rate_mbit":80,"loss":{"quiet_rounds":5,"quiet_hits":9}}`,
		"a negative count":      `{"max_mbit":1000,"rate_mbit":80,"loss":{"quiet_rounds":-5}}`,
		"from before them":      `{"max_mbit":1000,"rate_mbit":80,"limit_mbit":80}`,
	} {
		var r learnedRate
		if err := json.Unmarshal([]byte(body), &r); err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		resumed := Direction{Max: 1000}
		r.resume(&resumed, 0.9)

		if resumed.loss != (account{}) {
			t.Errorf("%s: resumed the loss account as %+v, want nothing counted", name, resumed.loss)
		}
	}
}

// A WITHHELD CUT IS IN THE REPORT, through the run's own step: a download at its
// line loses two of three probes in two rounds, which the run cuts for when it
// has counted nothing, and withholds when the quiet rounds lost probes as
// often; the report says which, the rounds withheld, and whose each direction's
// loss is taken to be.
func TestAWithheldCutIsInTheReport(t *testing.T) {
	t.Parallel()

	line := account{Quiet: 4000, QuietHits: 12, Filling: 4000, FillingHits: 12, Probing: 4000, ProbingHits: 12}

	for _, c := range []struct {
		loss  account
		cuts  int
		whose string
	}{
		{line, 0, "line"},
		{account{}, 1, "unknown"},
	} {
		prober := &fakeProber{reflectors: three, rtt: func(n int) map[string]time.Duration {
			answered := idle()
			if n == 50 || n == 51 {
				delete(answered, "8.8.8.8")
				delete(answered, "9.9.9.9")
			}

			return answered
		}}

		r := newRig(t, prober, 200)
		r.controller.Down.Rate, r.controller.Down.Limit, r.controller.Down.loss = 200, 200, c.loss
		// NO PROBE STARTS: the download stays at its line, judged as rounds there are.
		r.controller.Down.lastRaise = r.clock.Add(time.Hour)

		r.run(reportRounds)

		reports := r.reports()
		if len(reports) != 1 {
			t.Fatalf("%d reports after %v", len(reports), reportEvery)
		}

		a := attrs(reports[0])
		withheld := a["withheld_rounds"].Int64()

		if got := a["cuts"].Int64(); got != int64(c.cuts) || len(r.cuts()) != c.cuts || (c.cuts == 0) != (withheld > 0) {
			t.Errorf("a loss with the account %+v: %d cuts reported, %d logged and %d rounds withheld, want %d cuts "+
				"and rounds withheld only without one", c.loss, got, len(r.cuts()), withheld, c.cuts)
		}

		group := map[string]slog.Value{}
		for _, g := range a["down_loss"].Group() {
			group[g.Key] = g.Value
		}

		if got := group["whose"].String(); got != c.whose {
			t.Errorf("a loss with the account %+v is reported as the %s's, want the %s's", c.loss, got, c.whose)
		}
	}
}

// A DELAY THE LINE SHOWS AS OFTEN WHILE THE HOST IS QUIET IS NOT CUT FOR either,
// once it holds: four delayed rounds cut a download at its line when its delay
// account says the delay is the host's or cannot tell, and are withheld when the
// quiet rounds showed one as often.
func TestADelayTheLineShowsWhileQuietIsNotCutFor(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		delay account
		cut   bool
	}{
		"as often while quiet": {account{Quiet: 4000, QuietHits: 40, Filling: 4000, FillingHits: 40}, false},
		"the host's":           {account{Quiet: 4000, QuietHits: 4, Filling: 4000, FillingHits: 40}, true},
		"nothing counted":      {account{}, true},
	} {
		ctl := atLine(400)
		ctl.Down.Rate, ctl.Down.Limit, ctl.Down.delay = 400, 400, c.delay
		ctl.Down.lastRaise = at(0)

		cut := false
		for n := range 4 {
			cut = ctl.Step(moving(n, 5, 400, 40*time.Millisecond)) || cut
		}

		switch {
		case c.cut && (!cut || ctl.Down.Rate >= 400):
			t.Errorf("%s: a delay held four rounds left the download at %.1f, want it cut", name, ctl.Down.Rate)
		case !c.cut && (cut || ctl.Withheld != CauseDelay):
			t.Errorf("%s: the line's own delay moved the download to %.1f (withheld %v), want it withheld on delay",
				name, ctl.Down.Rate, ctl.Withheld)
		}
	}
}
