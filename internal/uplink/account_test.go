package uplink

import (
	"encoding/json"
	"log/slog"
	"math"
	"testing"
	"time"
)

// lineAccount is an account whose quiet rounds showed the signal as often as
// its busy and probing ones: the line's own.
var lineAccount = account{Quiet: 4000, QuietHits: 12, Busy: 4000, BusyHits: 12, Probing: 4000, ProbingHits: 12}

// A LOSS NO LONGER THAN A BLIP THAT THE LINE SHOWS AS OFTEN WHILE THE HOST IS
// QUIET IS NOT CUT FOR, once the quiet rounds say so, judged against rounds like
// the one it came in: a download at its found line, or probing past it, meets a
// loss across the reflectors in two rounds, which cuts it to DeepCut when the
// loss is the host's in rounds like that or when too few were counted to tell,
// and is withheld, the rate and the line left alone, when the quiet rounds lost
// probes as often.
func TestALossTheLineShowsWhileQuietIsNotCutFor(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		rate float64
		loss account
		cut  bool
	}{
		"at the line, as often while quiet": {80, lineAccount, false},
		"at the line, four times as often": {80, account{Quiet: 4000, QuietHits: 12, Busy: 4000,
			BusyHits: 48}, true},
		"at the line, too few quiet rounds": {80, account{Quiet: 100, QuietHits: 12, Busy: 4000,
			BusyHits: 12}, true},
		"at the line, too few quiet losses": {80, account{Quiet: 4000, QuietHits: 2, Busy: 4000,
			BusyHits: 2}, true},
		"at the line, nothing counted":  {80, account{}, true},
		"probing, as often while quiet": {82, lineAccount, false},
		"probing, no probe counted": {82, account{Quiet: 4000, QuietHits: 12, Busy: 4000,
			BusyHits: 12}, true},
		"probing, four times as often": {82, account{Quiet: 4000, QuietHits: 12, Probing: 400,
			ProbingHits: 5}, true},
		"probing, as often at the line": {82, account{Quiet: 4000, QuietHits: 12, Busy: 4000, BusyHits: 12,
			Probing: 400, ProbingHits: 5}, true},
		"at the line, as often probing": {80, account{Quiet: 4000, QuietHits: 12, Busy: 4000, BusyHits: 12,
			Probing: 400, ProbingHits: 5}, false},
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

// A SIGNAL LONGER THAN A BLIP IS CUT FOR, WHATEVER THE ACCOUNT SAYS: a loss, or a
// delay, the account calls the line's own is withheld while its rounds span a
// second, first to last, and cut for in the round it lasts longer. A line that
// shrank under the one found, a neighbour sharing it and an overrun gentle
// enough to dilute in hours of clean rounds all last as long as the traffic.
func TestASignalLongerThanABlipIsCutForWhateverTheAccountSays(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		round  func(n int) Observation
		cause  Cause
		first  int
		setOne func(*Direction)
	}{
		"a loss": {func(n int) Observation {
			if n == 0 {
				return probed(n, 5, 76, of3(time.Millisecond, true))
			}

			return probed(n, 5, 76, of3(0, false, "a", "b"))
		}, CauseLoss, 1, func(d *Direction) { d.loss = lineAccount }},
		"a delay": {func(n int) Observation { return moving(n, 5, 76, 40*time.Millisecond) }, CauseDelay, 0,
			func(d *Direction) { d.delay = lineAccount }},
	} {
		ctl := newController()
		ctl.Down.Rate, ctl.Down.Limit = 80, 80
		ctl.Down.lastRaise = at(0)
		c.setOne(&ctl.Down)

		cutAt := -1
		for n := range 8 {
			if ctl.Step(c.round(n)) && ctl.Cause != CauseNone {
				cutAt = n

				break
			}
		}

		// THE FIRST SHOWING AND THE LAST, Blip apart, are the longest withheld.
		want := c.first + ctl.Params.blipSpan() + 1

		if cutAt != want || ctl.Cause != c.cause {
			t.Errorf("%s the account calls the line's own was cut in round %d (cause %v), want in round %d, "+
				"once it lasted longer than %v", name, cutAt, ctl.Cause, want, ctl.Params.Blip)
		}
	}
}

// A DELAY NO LONGER THAN A BLIP THAT THE LINE SHOWS AS OFTEN WHILE THE HOST IS
// QUIET IS NOT CUT FOR either: three delayed rounds, a full window a second
// wide, cut a download at its line when its delay account says the delay is the
// host's or cannot tell, and are withheld when the quiet rounds showed one as
// often.
func TestADelayTheLineShowsWhileQuietIsNotCutFor(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		delay account
		cut   bool
	}{
		"as often while quiet": {account{Quiet: 4000, QuietHits: 40, Busy: 4000, BusyHits: 40}, false},
		"the host's":           {account{Quiet: 4000, QuietHits: 4, Busy: 4000, BusyHits: 40}, true},
		"nothing counted":      {account{}, true},
	} {
		ctl := atLine(400)
		ctl.Down.Rate, ctl.Down.Limit, ctl.Down.delay = 400, 400, c.delay
		ctl.Down.lastRaise = at(0)

		cut := false
		for n := range 3 {
			cut = ctl.Step(moving(n, 5, 400, 40*time.Millisecond)) || cut
		}

		switch {
		case c.cut && (!cut || ctl.Down.Rate >= 400):
			t.Errorf("%s: a delay over three rounds left the download at %.1f, want it cut", name, ctl.Down.Rate)
		case !c.cut && (cut || ctl.Withheld != CauseDelay):
			t.Errorf("%s: the line's own delay moved the download to %.1f (withheld %v), want it withheld on delay",
				name, ctl.Down.Rate, ctl.Withheld)
		}
	}
}

// AN ACCOUNT COUNTS ITS BANDS AND FORGETS AT ITS HALF-LIFE: a round is quiet
// only while the host moves under MinBlame each way, so a download moving a few
// Mbit/s beside a busy upload is not, and is in no band, since it is never
// blamed; probing past the line or with none found at nine tenths of it, and
// busy otherwise; every count halves over AccountHalfLife of rounds.
func TestAnAccountCountsItsBandsAndHalvesAtItsHalfLife(t *testing.T) {
	t.Parallel()

	c := newController()

	for _, b := range []struct {
		rate, limit, moving float64
		quiet               bool
		want                band
	}{
		{80, 80, 5, true, bandQuiet}, {80, 80, 5, false, bandNone}, {80, 80, 40, false, bandBusy},
		{80, 80, 72, false, bandBusy}, {100, 80, 72, false, bandProbing}, {100, 80, 71, false, bandBusy},
		{100, 0, 90, false, bandProbing}, {100, 0, 89, false, bandBusy}, {100, 80, 90, true, bandQuiet},
	} {
		d := &Direction{Rate: b.rate, Limit: b.limit}
		if got := c.bandOf(d, b.moving, b.quiet); got != b.want {
			t.Errorf("moving %.1f under a rate of %.0f and a line of %.0f, the host quiet %t, is band %d, want %d",
				b.moving, b.rate, b.limit, b.quiet, got, b.want)
		}
	}

	// THROUGH STEP: a download of 5 beside an upload of 50 is a busy round, not a
	// quiet one, and one of 5 beside 5 is quiet.
	for _, r := range []struct {
		up    float64
		quiet bool
	}{{50, false}, {5, true}} {
		ctl := newController()
		ctl.Step(probed(0, r.up, 5, of3(time.Millisecond, true)))

		if got := ctl.Down.loss.Quiet > 0; got != r.quiet {
			t.Errorf("a download of 5 beside an upload of %.0f counted %+v, want quiet %t", r.up, ctl.Down.loss,
				r.quiet)
		}
	}

	p := c.Params

	var a account
	a = a.counted(p, bandQuiet, true)
	a = a.counted(p, bandBusy, false)
	a = a.counted(p, bandProbing, true)

	if a.Quiet == 0 || a.QuietHits == 0 || a.Busy == 0 || a.BusyHits != 0 || a.Probing == 0 ||
		a.ProbingHits == 0 || a.QuietHits > 1 || a.ProbingHits > 1 {
		t.Fatalf("one quiet hit, one busy round and one probing hit counted %+v", a)
	}

	before := a.Quiet
	for range int(p.AccountHalfLife / Tick) {
		a = a.counted(p, bandBusy, false)
	}

	if got := a.Quiet / before; math.Abs(got-0.5) > 0.001 {
		t.Errorf("a half-life of rounds left %.4f of the quiet count, want a half", got)
	}
}

// A LOSS IS COUNTED AS THE CUT READS IT, the rule's dropping line: one reflector
// losing a probe once is no hit, which one reflector dropping its replies would
// otherwise raise in every band alike; a loss spread across the reflectors over
// two rounds, each round losing one of three, is, as the cut it would cause is.
func TestALossIsCountedAsTheCutReadsIt(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		rounds []Sample
		hits   float64
	}{
		"one stray loss":            {[]Sample{of3(time.Millisecond, true, "a")}, 0},
		"one reflector, two rounds": {[]Sample{of3(time.Millisecond, true, "a"), of3(time.Millisecond, true, "a")}, 0},
		"two reflectors, two rounds": {[]Sample{of3(time.Millisecond, true, "a"),
			of3(time.Millisecond, true, "b")}, 1},
	} {
		ctl := newController()
		for n, s := range c.rounds {
			ctl.Step(probed(n, 5, 5, s))
		}

		if got := ctl.Down.loss.QuietHits; math.Abs(got-c.hits) > 0.01 {
			t.Errorf("%s while the host is quiet counted %.2f quiet hits, want %.0f", name, got, c.hits)
		}
	}
}

// A RUN RESUMES THE ACCOUNTS AN EARLIER ONE RECORDED, aged by the time it was
// down, in a record of the same format, and takes one it could not have written
// as nothing counted; a record from before them resumes with nothing counted too.
func TestARunResumesTheAccountsItRecorded(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	d := Direction{Max: 1000, Rate: 80, Limit: 80,
		loss:  account{Quiet: 4000, QuietHits: 12, Busy: 3000, BusyHits: 9, Probing: 200, ProbingHits: 2},
		delay: account{Quiet: 4000, QuietHits: 6, Busy: 3000, BusyHits: 30}}

	body, err := json.Marshal(learnedOf(d, 80))
	if err != nil {
		t.Fatal(err)
	}

	var r learnedRate
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatal(err)
	}

	resumed := Direction{Max: 1000}
	r.resume(&resumed, 0.9, p, 0)

	if resumed.loss != d.loss || resumed.delay != d.delay {
		t.Errorf("a recorded loss %+v and delay %+v resumed as %+v and %+v", d.loss, d.delay, resumed.loss,
			resumed.delay)
	}

	// DOWN FOR A HALF-LIFE, it resumes half of every count.
	aged := Direction{Max: 1000}
	r.resume(&aged, 0.9, p, p.AccountHalfLife)

	if got := aged.loss.Quiet / d.loss.Quiet; math.Abs(got-0.5) > 1e-9 ||
		math.Abs(aged.delay.BusyHits-d.delay.BusyHits/2) > 1e-9 {
		t.Errorf("down for a half-life, the accounts resumed as %+v and %+v, want half of every count",
			aged.loss, aged.delay)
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
		r.resume(&resumed, 0.9, p, 0)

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

	for _, c := range []struct {
		loss  account
		cuts  int
		whose string
	}{
		{lineAccount, 0, "line"},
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

// A CUT KEEPS ONLY THE LOSS IT WAS TAKEN ON AS ITS EVIDENCE: a delay that cuts
// beside a blip of loss the account withholds is a delay cut, and keeps no loss
// to judge the next cut by, since the blip ends on its own and would credit the
// next with having helped; taken on both, the cut keeps the loss.
func TestACutKeepsOnlyTheLossItWasTakenOn(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		loss  account
		cause Cause
		kept  bool
	}{
		"the loss the line's own": {lineAccount, CauseDelay, false},
		// COULD NOT TELL, the loss cuts a round before the delay fills its window.
		"the loss could not tell": {account{}, CauseLoss, true},
	} {
		c := c
		ctl := atLine(400)
		ctl.Down.Rate, ctl.Down.Limit, ctl.Down.loss = 400, 400, c.loss
		ctl.Down.lastRaise = at(0)

		cause := CauseNone
		for n, lost := range []string{"a", "b", "a"} {
			ctl.Step(probed(n, 5, 400, of3(40*time.Millisecond, true, lost)))

			if ctl.Cause != CauseNone {
				cause = ctl.Cause

				break
			}
		}

		if cause != c.cause || (ctl.Down.cutTally != nil) != c.kept {
			t.Errorf("%s: a delay beside a blip of loss cut on %v keeping loss evidence %t, want %v and %t",
				name, cause, ctl.Down.cutTally != nil, c.cause, c.kept)
		}
	}
}

// A CUT KEEPS ONLY THE DELAY IT WAS TAKEN ON AS ITS EVIDENCE too: a loss that
// cuts beside a delay the account withholds keeps no delay to judge the next
// cut by, and one taken on both keeps it.
func TestACutKeepsOnlyTheDelayItWasTakenOn(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		delay account
		kept  bool
	}{
		"the delay the line's own": {lineAccount, false},
		"the delay could not tell": {account{}, true},
	} {
		ctl := atLine(400)
		ctl.Down.Rate, ctl.Down.Limit, ctl.Down.delay = 400, 400, c.delay
		ctl.Down.lastRaise = at(0)

		cut := false
		for n, lost := range []string{"", "a", "b"} {
			if ctl.Step(probed(n, 5, 400, of3(40*time.Millisecond, true, lost))) && ctl.Cause != CauseNone {
				cut = true

				break
			}
		}

		if !cut || ctl.Down.cutReflectors.known != c.kept {
			t.Errorf("%s: a loss beside a delay cut %t keeping delay evidence %t, want a cut keeping %t", name, cut,
				ctl.Down.cutReflectors.known, c.kept)
		}
	}
}

// A BLIP THAT RECURS IS NO BLIP: a loss the account calls the line's own is
// withheld once, and the same short loss seconds later, within Recur, is cut
// for; a blip minutes later is withheld again.
func TestABlipThatRecursIsCutFor(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		gap  int
		cuts bool
	}{
		"four seconds later": {8, true},
		"a minute later":     {120, false},
	} {
		ctl := newController()
		ctl.Down.Rate, ctl.Down.Limit, ctl.Down.loss = 80, 80, lineAccount
		ctl.Down.lastRaise = at(0).Add(time.Hour)

		blip := func(from int) bool {
			ctl.Step(probed(from, 5, 76, of3(time.Millisecond, true)))
			ctl.Step(probed(from+1, 5, 76, of3(0, false, "a", "b")))

			return ctl.Step(probed(from+2, 5, 76, of3(0, false, "a", "b"))) && ctl.Cause != CauseNone
		}

		if blip(0) || ctl.Withheld != CauseLoss {
			t.Fatalf("%s: the first blip cut %v, want it withheld", name, ctl.Cause)
		}

		// CLEAR ROUNDS BETWEEN, so the window holds no loss of the first.
		for n := 3; n < 3+c.gap; n++ {
			ctl.Step(probed(n, 5, 76, of3(time.Millisecond, true)))
		}

		if got := blip(3 + c.gap); got != c.cuts {
			t.Errorf("%s: a second blip cut %t (withheld %v), want %t", name, got, ctl.Withheld, c.cuts)
		}
	}
}
