package uplink

import (
	"encoding/binary"
	"log/slog"
	"math"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testRouter = "192.0.2.1"

// standingRig steps a controller through rounds of a steady line: what the host moves,
// the reflectors' and the router's rise, and who the router is.
type standingRig struct {
	c              *Controller
	n              int
	delays, router Delays
}

type stretch struct {
	rounds         int
	up, down       float64
	path, router   time.Duration
	lost, noRouter bool
	who            string
}

func newStandingRig() *standingRig {
	r := &standingRig{c: proven(true, true)}
	r.run(stretch{rounds: 20})

	return r
}

func (r *standingRig) run(s stretch) {
	const ms = time.Millisecond

	for range s.rounds {
		answered := map[string]time.Duration{"a": 7*ms + s.path, "b": 9*ms + s.path, "c": 12*ms + s.path}
		if s.lost && r.n%2 == 0 {
			delete(answered, "a")
			delete(answered, "b")
		}

		o := probed(r.n, max(s.up, 0.2), max(s.down, 0.2), r.delays.Observe([]string{"a", "b", "c"}, answered))
		o.RouterAddr = testRouter
		if s.who != "" {
			o.RouterAddr = s.who
		}

		rtt := map[string]time.Duration{o.RouterAddr: ms + s.router}
		if s.noRouter {
			rtt = nil
		}

		// ASKED EVERY OTHER ROUND, as the pinger asks it.
		if r.n%routerEvery == 0 {
			o.Router = r.router.Observe([]string{o.RouterAddr}, rtt)
		} else if base, ok := r.router.baseline[o.RouterAddr]; ok {
			o.Router.Baselines = map[string]time.Duration{o.RouterAddr: base}
		}

		r.c.Step(o)
		r.delays.rebase(r.c.Rebase)
		r.n++
	}
}

// longer cuts the download for a path that grew 17 ms and then leaves the host quiet
// for quiet rounds, with the router as given.
func (r *standingRig) longer(quiet int, router stretch) {
	r.run(stretch{rounds: 8, down: 60, path: 17 * time.Millisecond})

	router.rounds, router.path = quiet, 17*time.Millisecond
	r.run(router)
}

// A PATH THAT GREW IS READ ONLY WITH EVERYTHING THAT SAYS SO: a whole quiet minute,
// and the router proved each way, the same one, answering, and no higher.
func TestALastingRiseIsReadAsALongerPathOnlyWithEveryProof(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for name, tc := range map[string]struct {
		before func(c *Controller)
		quiet  int
		router stretch
		what   string
		why    string
	}{
		"every proof":              {quiet: quietRounds, what: readPath, why: "did not rise"},
		"a round short of quiet":   {quiet: quietRounds - 1},
		"the router rose":          {quiet: quietRounds, router: stretch{router: 5 * ms}, what: readUnsure, why: "rose with it"},
		"another router":           {quiet: quietRounds, router: stretch{who: "192.0.2.2"}, what: readUnsure, why: "changed or answered too few"},
		"the router went silent":   {quiet: quietRounds, router: stretch{noRouter: true}, what: readUnsure, why: "changed or answered too few"},
		"never proved for uploads": {before: func(c *Controller) { c.proof.Up = time.Time{} }, quiet: quietRounds, what: readUnsure, why: "each way"},
		"never proved for downloads": {before: func(c *Controller) { c.proof.Down = time.Time{} }, quiet: quietRounds, what: readUnsure,
			why: "each way"},
		"another router proved": {before: func(c *Controller) { c.proof.Router = "192.0.2.9" }, quiet: quietRounds, what: readUnsure, why: "each way"},
		"proved over three days ago": {before: func(c *Controller) { c.proof.Down = at(0).Add(-proofAge) }, quiet: quietRounds,
			what: readUnsure, why: "each way"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newStandingRig()
			if tc.before != nil {
				tc.before(r.c)
			}

			r.longer(tc.quiet, tc.router)

			if got := r.c.reading; got.what != tc.what || !strings.Contains(got.why, tc.why) {
				t.Fatalf("read %q because %q, want %q because %q", got.what, got.why, tc.what, tc.why)
			}

			given := r.c.Down.Limit == 84
			if given != (tc.what == readPath) {
				t.Errorf("read as %q, the line stands at %.1f of the 84 it was", tc.what, r.c.Down.Limit)
			}

			if drifts := r.c.Down.drift.To == 84; drifts != (tc.what == readUnsure) {
				t.Errorf("read as %q, the line drifts back to %.1f", tc.what, r.c.Down.drift.To)
			}

			// AND THE LONGER PATH IS WHAT A QUEUE IS NOW MEASURED FROM.
			if base := r.delays.baseline["a"]; tc.what == readPath && base != 24*ms {
				t.Errorf("the baseline is %v after the path was taken as it is, want 24ms", base)
			} else if tc.what != readPath && base > 10*ms {
				t.Errorf("the baseline is %v though nothing proved a longer path", base)
			}
		})
	}
}

// ONLY WHAT THE RISE'S OWN DELAY CUTS FOUND IS GIVEN BACK: a line found before it stays,
// and so does one a loss beside it found.
func TestALongerPathGivesBackOnlyWhatItsOwnCutsTook(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	r := newStandingRig()
	r.c.Up.Limit = 31
	r.longer(quietRounds, stretch{})

	if r.c.Up.Limit != 31 || r.c.Down.Limit != 84 {
		t.Errorf("the lines are %.1f up and %.1f down, want the older 31 left and 84 given back", r.c.Up.Limit, r.c.Down.Limit)
	}

	r = newStandingRig()
	r.run(stretch{rounds: 5, down: 60, path: 17 * ms})
	r.run(stretch{rounds: 12, down: 50, path: 17 * ms, lost: true})

	found := r.c.Down.Limit
	if r.c.Down.lastCause != CauseDelayAndLoss && r.c.Down.lastCause != CauseLoss {
		t.Fatalf("the last cut was taken on %v; this needs one on loss", r.c.Down.lastCause)
	}

	r.run(stretch{rounds: quietRounds, path: 17 * ms})

	if r.c.reading.what != readPath || r.c.Down.Limit != found {
		t.Errorf("read as %q, a line a loss found at %.1f went to %.1f", r.c.reading.what, found, r.c.Down.Limit)
	}
}

// A QUEUE THAT DRAINS WHEN THE HOST GOES QUIET IS ITS OWN: the line it found stands, and
// a router that rose with it is trusted from then, for that direction alone.
func TestAnOwnQueueKeepsItsLineAndProvesTheRouter(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for name, tc := range map[string]struct {
		queue    stretch
		up, down bool
	}{
		"a download":                      {stretch{rounds: 8, down: 60, path: 40 * ms, router: 40 * ms}, false, true},
		"an upload":                       {stretch{rounds: 8, up: 30, path: 40 * ms, router: 40 * ms}, true, false},
		"both at once":                    {stretch{rounds: 8, up: 30, down: 60, path: 40 * ms, router: 40 * ms}, false, false},
		"a router that did not rise":      {stretch{rounds: 8, down: 60, path: 40 * ms}, false, false},
		"a queue too short to be sure of": {stretch{rounds: 4, down: 60, path: 40 * ms, router: 40 * ms}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newStandingRig()
			r.c.proof = proof{}
			r.run(tc.queue)
			found := r.c.Down.Limit
			r.run(stretch{rounds: quietRounds})

			if r.c.reading.what != readOwn {
				t.Fatalf("read as %q: %s", r.c.reading.what, r.c.reading.why)
			}

			if up, down := !r.c.proof.Up.IsZero(), !r.c.proof.Down.IsZero(); up != tc.up || down != tc.down {
				t.Errorf("the router is proved up %v and down %v, want %v and %v", up, down, tc.up, tc.down)
			}

			if r.c.Down.Limit != found || r.c.Down.drift.To != 0 {
				t.Errorf("the line went from %.1f to %.1f, drifting to %.1f; its own queue found it", found,
					r.c.Down.Limit, r.c.Down.drift.To)
			}
		})
	}
}

// A HOST THAT IS NEVER QUIET IS NOT GUESSED AT for ten minutes, and then not told.
func TestARiseUnderAHostThatIsNeverQuietIsUnread(t *testing.T) {
	t.Parallel()

	r := newStandingRig()
	start := r.n
	for r.c.reading.what == "" && r.n < start+30*minute {
		r.run(stretch{rounds: 1, down: 20, path: 60 * time.Millisecond})
	}

	if waited := at(r.n).Sub(at(start)); r.c.reading.what != readUnsure || waited < unreadAfter || waited > unreadAfter+10*time.Second {
		t.Errorf("read as %q after %v, want it unread after %v", r.c.reading.what, waited, unreadAfter)
	}
}

// drifting is a rig whose download's line was cut to 12 of the 84 it was found at, with
// nobody able to say why.
func drifting() *standingRig {
	r := newStandingRig()
	r.c.Down.Limit, r.c.Down.Rate = 12, 11
	r.c.Down.startDrift(84, at(r.n))

	return r
}

// AN UNREAD LINE COMES BACK IN ABOUT FORTY MINUTES WITH NO TRAFFIC, and never past where
// it was.
func TestAnUnreadLineDriftsBackWithoutTraffic(t *testing.T) {
	t.Parallel()

	r := drifting()
	r.run(stretch{rounds: 20 * minute})

	if got := r.c.Down.Limit; got < 30 || got > 34 {
		t.Errorf("twenty minutes on the line is at %.1f, want about 32", got)
	}

	r.run(stretch{rounds: 60 * minute})

	if r.c.Down.Limit != 84 || r.c.Down.drift.To != 0 {
		t.Errorf("the line stands at %.1f, drifting to %.1f; want it back at 84 and no further", r.c.Down.Limit, r.c.Down.drift.To)
	}
}

// AT THE FIRST SIGN OF A QUEUE OR A LOSS IT FALLS BACK TO WHERE IT BEGAN, whoever is
// moving, on half the rise that is a queue otherwise, and waits twice as long each time,
// an hour at most.
func TestADriftFallsBackAtTheFirstSignAndWaitsLonger(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for name, sign := range map[string]stretch{
		"a queue half the usual": {rounds: 6, path: 10 * ms},
		"the reflectors' losses": {rounds: 8, lost: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := drifting()

			for i, want := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute,
				time.Hour, time.Hour} {
				for r.c.Down.Limit < 20 {
					r.run(stretch{rounds: 1})
				}

				r.c.Down.Rate = 18
				r.run(sign)

				if r.c.Down.Limit != 12 || r.c.Down.Rate > 12 {
					t.Fatalf("sign %d left the line at %.1f and the rate at %.1f, want 12 at most", i, r.c.Down.Limit, r.c.Down.Rate)
				}

				stopped := r.n
				for r.c.Down.Limit == 12 && r.n < stopped+90*minute {
					r.run(stretch{rounds: 1})
				}

				if held := at(r.n).Sub(at(stopped)); held < want-5*time.Second || held > want+15*time.Second {
					t.Fatalf("sign %d held the line for %v, want %v", i, held, want)
				}
			}
		})
	}

	// THE SAME RISE IS NO QUEUE WHILE NOTHING DRIFTS.
	r := newStandingRig()
	r.run(stretch{rounds: 8, down: 60, path: 10 * ms})

	if r.c.Down.Limit != 84 {
		t.Errorf("10 ms cut a line that was not drifting, to %.1f", r.c.Down.Limit)
	}
}

// A STEP THAT ONLY LOWERED A RATE SAYS SO, or CAKE is never told.
func TestAFallBackIsAppliedThoughNothingWasCut(t *testing.T) {
	t.Parallel()

	r := drifting()
	for r.c.Down.Limit < 20 {
		r.run(stretch{rounds: 1})
	}

	r.c.Down.Rate = 18

	for range 6 {
		before := r.c.Down.Rate
		o := probed(r.n, 0.2, 0.2, r.delays.Observe([]string{"a", "b", "c"}, map[string]time.Duration{
			"a": 20 * time.Millisecond, "b": 22 * time.Millisecond, "c": 25 * time.Millisecond}))
		changed := r.c.Step(o)
		r.n++

		if r.c.Down.Rate < before {
			if !changed || r.c.Cause != CauseNone {
				t.Fatalf("the rate fell from %.1f to %.1f with changed %v and cause %v", before, r.c.Down.Rate, changed, r.c.Cause)
			}

			return
		}
	}

	t.Fatal("the rate never fell back")
}

// WHAT A RESTART WOULD LOSE IS RECORDED: the drift, the router's proof, and a rise still
// open, whose line the next run could never tell was cut for nothing.
func TestARestartKeepsTheDriftAndTheProof(t *testing.T) {
	dir := t.TempDir()
	old := LearnedFile
	LearnedFile = filepath.Join(dir, "learned")
	t.Cleanup(func() { LearnedFile = old })

	r := newStandingRig()
	r.run(stretch{rounds: 8, down: 60, path: 17 * time.Millisecond})

	if r.c.rise == nil || r.c.Down.Limit >= 84 {
		t.Fatalf("no rise is open, or the line stands at %.1f; this needs a cut not yet read", r.c.Down.Limit)
	}

	now := time.Now()
	r.c.proof = proof{Router: testRouter, Up: now, Down: now}
	log := slog.New(slog.DiscardHandler)
	where := nic{iface: "none0", index: "7", boot: "b"}
	rememberer(log, r.c, where)(r.c.Up.Rate, r.c.Down.Rate)

	next := newRunController(1000, Options{Params: DefaultParams(), MaxDown: 100})
	resumeLearned(log, next, where)

	if d := next.Down.drift; d.To != 84 || d.From != next.Down.Limit || d.Hold != driftHold {
		t.Errorf("the next run drifts %+v from a line at %.1f, want back to 84", d, next.Down.Limit)
	}

	if next.Up.drift.To != 0 {
		t.Errorf("the upload, never cut, drifts to %.1f", next.Up.drift.To)
	}

	if !next.proof.holds(testRouter, now.Add(time.Second)) {
		t.Errorf("the next run has the proof %+v", next.proof)
	}
}

func TestADriftNoShaperWroteIsNotResumed(t *testing.T) {
	t.Parallel()

	good := drift{To: 84, From: 12, Hold: driftHold}
	if !good.valid(12) {
		t.Fatal("a drift this shaper writes was refused")
	}

	for name, bad := range map[string]drift{
		"no end":      {From: 12, Hold: driftHold},
		"backwards":   {To: 12, From: 84, Hold: driftHold},
		"not finite":  {To: math.Inf(1), From: 12, Hold: driftHold},
		"no hold":     {To: 84, From: 12},
		"a long hold": {To: 84, From: 12, Hold: 2 * driftHoldMost},
	} {
		if bad.valid(12) {
			t.Errorf("%s: %+v was taken", name, bad)
		}
	}

	if good.valid(0) {
		t.Error("a drift with no line to drift was taken")
	}
}

// THE JOURNAL SAYS WHICH ROW WAS READ AND WHY, and that a line has stood far under its
// ceiling for over an hour. Through the stepper, so what a run is told is what is logged.
func TestTheRunSaysWhatItReadAndThatALineStandsLow(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	p := &fakeProber{reflectors: three, rtt: func(round int) map[string]time.Duration {
		up := time.Duration(0)
		if round >= 20 {
			up = 17 * ms
		}

		answers := idle()
		for r := range answers {
			answers[r] += up
		}

		return answers
	}, router: func(round int) (string, time.Duration, bool) {
		if round%routerEvery != 0 {
			return "", 0, false
		}

		return testRouter, ms, true
	}}
	r := newRig(t, p, 0.2)
	r.controller.Down.Capped, r.controller.Down.Max, r.controller.Down.Limit, r.controller.Down.Rate = true, 100, 40, 36
	r.controller.proof = proof{Router: testRouter, Up: r.clock, Down: r.clock}

	r.run(65 * minute)

	var said, last map[string]slog.Value
	reads := 0

	for _, rec := range r.log.list {
		switch rec.Message {
		case "read a rise in the line's delay that lasted":
			said = attrs(rec)
			reads++
		case "the line since the last report":
			last = attrs(rec)
		}
	}

	if reads != 1 || said["as"].String() != readPath || !strings.Contains(said["because"].String(), "did not rise") {
		t.Errorf("the reading was logged %d times: %v", reads, said)
	}

	if last["last_rise"].String() != readPath || !strings.Contains(last["last_rise_because"].String(), "did not rise") || !last["router_trusted"].Equal(slog.BoolValue(true)) {
		t.Errorf("the report says %v of the rise", last)
	}

	_, up := last["up_far_below_ceiling_for"]
	if down, ok := last["down_far_below_ceiling_for"]; !ok || down.Duration() < time.Hour || up {
		t.Errorf("the report says %v down and %v up of a download held at 40 of 100 for an hour",
			last["down_far_below_ceiling_for"], last["up_far_below_ceiling_for"])
	}
}

// expired is a router's word that an echo died there, quoting it behind an IP header
// with options bytes of them.
func expired(id, seq uint16, options int) []byte {
	msg := append([]byte{11, 0, 0, 0, 0, 0, 0, 0}, make([]byte, 20+options)...)
	msg[8] = 0x40 | byte((20+options)/4)
	msg[8+9] = 1

	return append(msg, echo(id, seq)...)
}

func TestOnlyTheRoutersWordForThisRoundsProbeIsTaken(t *testing.T) {
	t.Parallel()

	for _, options := range []int{0, 8} {
		if !isExpired(expired(7, 9, options), 7, 9) {
			t.Errorf("an answer quoting %d bytes of options was refused", options)
		}
	}

	change := func(at int, to byte) []byte {
		msg := expired(7, 9, 0)
		msg[at] = to

		return msg
	}
	reply := make([]byte, 8)
	binary.BigEndian.PutUint16(reply[4:], 7)
	binary.BigEndian.PutUint16(reply[6:], 9)

	for name, msg := range map[string][]byte{
		"another round": expired(7, 8, 0), "another's probe": expired(6, 9, 0), "cut short": expired(7, 9, 0)[:35],
		"unreachable": change(0, 3), "reassembly": change(1, 1), "not IPv4": change(8, 0x65), "not ICMP": change(17, 17),
		"a short header": change(8, 0x44), "a quoted reply": change(28, 0), "an echo's reply": reply, "nothing": nil,
	} {
		if isExpired(msg, 7, 9) {
			t.Errorf("%s was taken for the router's answer", name)
		}
	}
}

// THE REAL SOCKET, where this process may open one: a probe that is to die past the
// gateway leaves the hop limit as it was, or every reflector after it would be lost.
func TestTheRoutersProbeLeavesTheHopLimitAsItWas(t *testing.T) {
	p, err := NewPinger(t.Context(), []string{"127.0.0.1"}, "")
	if err != nil {
		t.Skipf("no raw socket here: %v", err)
	}
	defer p.Close()

	before, err := p.ttl.TTL()
	if err != nil {
		t.Fatal(err)
	}

	// TWICE, so one of them asks the router.
	if _, err := p.Round(t.Context(), 2*time.Second); err != nil {
		t.Fatal(err)
	}

	answered, err := p.Round(t.Context(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	after, err := p.ttl.TTL()
	if err != nil || after != before || before == routerHop {
		t.Errorf("the hop limit went from %d to %d (%v)", before, after, err)
	}

	if _, ok := answered["127.0.0.1"]; !ok {
		t.Error("the reflector was not heard")
	}

	if addr, _, _ := p.Router(); addr != "" && net.ParseIP(addr) == nil {
		t.Errorf("the router is %q", addr)
	}
}
