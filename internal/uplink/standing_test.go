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
	c                       *Controller
	n                       int
	delays, router, gateway Delays
}

type stretch struct {
	rounds         int
	up, down       float64
	path, router   time.Duration
	lost, noRouter bool
	who            string
	// blind is no reflector answering, and gateway how far the gateway stands up.
	blind, noGateway bool
	gateway          time.Duration
}

func newStandingRig() *standingRig {
	r := &standingRig{c: proven(true, true)}
	// AN HOUR OF QUIET that showed no delay, so a direction's own queue can be told.
	r.c.Up.delay, r.c.Down.delay = account{Quiet: 7200}, account{Quiet: 7200}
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

		if s.blind {
			answered = nil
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
		}

		stood := map[string]time.Duration{"g": ms + s.gateway}
		if s.noGateway {
			stood = nil
		}

		o.Gateway = r.gateway.Observe([]string{"g"}, stood)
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
func TestOwnQueuesKeepTheirLineAndProveTheRouter(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for name, tc := range map[string]struct {
		queue    stretch
		up, down bool
	}{
		"a download":                     {stretch{rounds: 8, down: 60, path: 40 * ms, router: 40 * ms}, false, true},
		"an upload":                      {stretch{rounds: 8, up: 30, path: 40 * ms, router: 40 * ms}, true, false},
		"both at once":                   {stretch{rounds: 8, up: 30, down: 60, path: 40 * ms, router: 40 * ms}, false, false},
		"a router that did not rise":     {stretch{rounds: 8, down: 60, path: 40 * ms}, false, false},
		"queues too short to be sure of": {stretch{rounds: 3, down: 60, path: 40 * ms, router: 40 * ms}, false, false},
		// A HOST'S LIGHT TRAFFIC BESIDE A NEIGHBOUR'S QUEUE is cut for nothing.
		"a stalled gateway": {stretch{rounds: 8, down: 60, path: 40 * ms, router: 40 * ms, gateway: 40 * ms}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newStandingRig()
			r.c.proof = proof{}
			r.c.proof = proof{Router: "192.0.2.9", Up: at(0), Down: at(0)}
			r.run(tc.queue)
			// SO BOTH QUEUES BEGIN IN A ROUND THAT ASKS THE ROUTER.
			r.run(stretch{rounds: quietRounds + tc.queue.rounds%2})

			if r.c.proof.Router != "192.0.2.9" {
				t.Fatalf("one queue proved the router: %+v", r.c.proof)
			}

			tc.queue.down *= 0.8
			tc.queue.up *= 0.8
			r.run(tc.queue)
			found := r.c.Down.Limit
			r.run(stretch{rounds: quietRounds})

			if proved := r.c.proof.Router == testRouter; proved != (tc.up || tc.down) {
				t.Errorf("the router proved is %q", r.c.proof.Router)
			} else if !proved {
				r.c.proof = proof{}
			}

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
	r.c.Up.Limit, r.c.Up.Rate = 30, 27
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
		// CONFIRMED IN A ROUND THAT DID NOT ASK THE ROUTER.
		if round >= 21 {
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

	var said, first, last map[string]slog.Value
	reads := 0

	for _, rec := range r.log.list {
		switch rec.Message {
		case "read a rise in the line's delay that lasted":
			said = attrs(rec)
			reads++
		case "the line since the last report":
			last = attrs(rec)
			if first == nil {
				first = last
			}
		}
	}

	if reads != 1 || said["as"].String() != readPath || !strings.Contains(said["because"].String(), "did not rise") {
		t.Errorf("the reading was logged %d times: %v", reads, said)
	}

	if last["last_rise"].String() != readPath || !strings.Contains(last["last_rise_because"].String(), "did not rise") || !last["router_trusted"].Equal(slog.BoolValue(true)) {
		t.Errorf("the report says %v of the rise", last)
	}

	if _, ok := first["down_far_below_ceiling_for"]; ok || first == nil {
		t.Errorf("the first report already says the line stands low: %v", first)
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

// THE CONTROLLER MADE FOR A RUN KNOWS WHICH CEILINGS WERE SET, and only a line under one
// of those is said to stand low.
func TestOnlyAConfiguredCeilingIsCapped(t *testing.T) {
	t.Parallel()

	c := newRunController(1000, Options{Params: DefaultParams(), MaxDown: 100})
	if c.Up.Capped || !c.Down.Capped {
		t.Errorf("up %v and down %v are capped, want the download alone", c.Up.Capped, c.Down.Capped)
	}
}

// A NEIGHBOUR'S QUEUE BESIDE THIS HOST'S TRAFFIC PROVES NO ROUTER: not one no cut was
// taken for, not one that outlived the cut, and not one of a direction whose delays show
// as often with the host quiet.
func TestANeighboursQueueProvesNoRouter(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	queue := stretch{rounds: 8, down: 60, path: 40 * ms, router: 40 * ms}

	for name, twice := range map[string]func(r *standingRig){
		"no cut": func(r *standingRig) {
			r.run(stretch{rounds: 6, down: 60})
			r.run(stretch{rounds: 8, down: 12, path: 40 * ms, router: 40 * ms})
			r.run(stretch{rounds: quietRounds})
		},
		"it outlived the cut": func(r *standingRig) {
			r.run(stretch{rounds: 80, down: 60, path: 40 * ms, router: 40 * ms})
			r.run(stretch{rounds: 2 * drainRounds, down: 60})
		},
		"as often when quiet": func(r *standingRig) {
			r.c.Down.delay = account{Quiet: 7200, QuietHits: 5400}
			r.run(queue)
			r.run(stretch{rounds: quietRounds})
		},
		"too little quiet to tell": func(r *standingRig) {
			r.c.Down.delay = account{Quiet: 100}
			r.run(queue)
			r.run(stretch{rounds: drainRounds + 2, down: 20})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newStandingRig()
			r.c.proof = proof{}

			for range 3 {
				twice(r)
			}

			if !r.c.proof.Down.IsZero() || !r.c.proof.Up.IsZero() {
				t.Errorf("the router is proved: %+v", r.c.proof)
			}
		})
	}

	// THE SAME QUEUE, CUT FOR AND DRAINED AT ONCE WITH THE HOST STILL MOVING, does.
	r := newStandingRig()
	r.c.proof = proof{}

	for range 2 {
		r.run(queue)
		r.run(stretch{rounds: drainRounds + 2, down: 20})
	}

	if r.c.proof.Down.IsZero() || r.c.proof.Router != testRouter {
		t.Errorf("two of the host's own queues proved nothing: %+v", r.c.proof)
	}

	// AND TWO MORE IT DID NOT RISE IN TAKE THAT BACK.
	for range 2 {
		r.run(stretch{rounds: 8, down: 60, path: 40 * ms})
		r.run(stretch{rounds: drainRounds + 2, down: 20})
	}

	if !r.c.proof.Down.IsZero() {
		t.Errorf("a router that no longer rises is still proved: %+v", r.c.proof)
	}
}

// A QUEUE THAT WENT WHILE THE HOST MOVED IS OVER: its line stands through whatever milder
// rise comes later, a restart, and hours of a host that is never quiet.
func TestARiseThatWentIsNotReadAgain(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for name, after := range map[string]stretch{
		"a milder rise, the router down": {rounds: quietRounds, path: 10 * ms},
		"a milder rise, the router up":   {rounds: quietRounds, path: 10 * ms, router: 10 * ms},
		"a host never quiet":             {rounds: 12 * minute, down: 20},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newStandingRig()
			r.run(stretch{rounds: 8, down: 60, path: 40 * ms, router: 40 * ms})
			r.run(stretch{rounds: drainRounds + 2, down: 20})

			if r.c.rise != nil || r.c.reading.what != readOwn || r.c.Down.Limit != 60 || r.c.pendingDrift(1, at(r.n)).To != 0 {
				t.Fatalf("read as %q with the line at %.1f, still open %v", r.c.reading.what, r.c.Down.Limit, r.c.rise != nil)
			}

			r.run(after)

			if r.c.Down.Limit != 60 || r.c.Down.drift.To != 0 {
				t.Errorf("the line this host's queue found at 60 is at %.1f, drifting to %.1f", r.c.Down.Limit, r.c.Down.drift.To)
			}
		})
	}

	// AND THE NEXT RISE GIVES BACK ONLY WHAT IT TOOK ITSELF.
	r := newStandingRig()
	r.run(stretch{rounds: 8, down: 60, path: 40 * ms, router: 40 * ms})
	r.run(stretch{rounds: drainRounds + 2, down: 20})
	r.run(stretch{rounds: 8, down: 50, path: 17 * ms})

	if r.c.Down.Limit >= 60 {
		t.Fatalf("the second rise left the line at %.1f; this needs it cut", r.c.Down.Limit)
	}

	r.run(stretch{rounds: quietRounds, path: 17 * ms})

	if r.c.reading.what != readPath || r.c.Down.Limit != 60 {
		t.Errorf("read as %q with the line at %.1f, want the 60 the first queue found", r.c.reading.what, r.c.Down.Limit)
	}
}

// WHAT THE QUIET MINUTE MUST SHOW: the same thing for nearly all of it, in one piece,
// after the queue has had its time to drain, and measured.
func TestTheQuietMinuteIsReadWhole(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	cut := stretch{rounds: 8, down: 60, path: 17 * ms}

	r := newStandingRig()
	r.run(cut)

	for range quietRounds / 6 {
		r.run(stretch{rounds: 3, path: 17 * ms})
		r.run(stretch{rounds: 3})
	}

	if got := r.c.reading; got.what != readUnsure || !strings.Contains(got.why, "came and went") || r.c.Down.Limit == 84 {
		t.Errorf("a rise that came and went is read %q because %q", got.what, got.why)
	}

	r = newStandingRig()
	r.run(cut)
	r.run(stretch{rounds: 60, path: 17 * ms})
	r.run(stretch{rounds: 1, down: 20, path: 17 * ms})
	r.run(stretch{rounds: quietRounds - 1, path: 17 * ms})

	if r.c.reading.what != "" {
		t.Errorf("two quiet stretches were added into one, read %q", r.c.reading.what)
	}

	// THE TWO-SECOND WINDOW keeps the host moving into the first quiet rounds.
	r.run(stretch{rounds: 6, path: 17 * ms})

	if r.c.reading.what != readPath {
		t.Errorf("a whole quiet minute is read %q", r.c.reading.what)
	}

	r = newStandingRig()
	r.run(stretch{rounds: 8, down: 60, path: 40 * ms, router: 40 * ms})
	r.run(stretch{rounds: 15, path: 40 * ms, router: 40 * ms})
	r.run(stretch{rounds: 105})

	if r.c.reading.what != readOwn {
		t.Errorf("a queue that took eight seconds to drain is read %q because %q", r.c.reading.what, r.c.reading.why)
	}

	r = newStandingRig()
	r.run(cut)
	r.run(stretch{rounds: quietRounds, blind: true})

	if got := r.c.reading; got.what != readUnsure || !strings.Contains(got.why, "answered too few") {
		t.Errorf("a minute nothing answered in is read %q because %q", got.what, got.why)
	}
}

// WITH NO LINE FOUND BEFORE, a rise nobody can read lets it back only to what the host
// had moved, and a longer path to none found.
func TestALineWithNoneBeforeGoesBackToWhatWasMoved(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for trust, what := range map[bool]string{false: readUnsure, true: readPath} {
		r := newStandingRig()
		r.c.Down.Limit, r.c.Down.Rate = 0, 25

		if !trust {
			r.c.proof = proof{}
		}

		r.run(stretch{rounds: 4, down: 20})
		r.run(stretch{rounds: 8, down: 15, path: 17 * ms})

		if r.c.Down.Limit != 15 {
			t.Fatalf("the cuts found a line at %.1f, want 15", r.c.Down.Limit)
		}

		r.run(stretch{rounds: quietRounds, path: 17 * ms})

		if r.c.reading.what != what {
			t.Fatalf("read as %q, want %q", r.c.reading.what, what)
		}

		if trust && r.c.Down.Limit != 0 {
			t.Errorf("a longer path left a line of %.1f where there was none", r.c.Down.Limit)
		}

		if !trust && r.c.Down.drift.To != 20 {
			t.Errorf("the line drifts to %.1f, want the 20 the host had moved", r.c.Down.drift.To)
		}
	}
}

// A CUT SOMETHING ELSE CALLED FOR FINDS A LINE NOTHING GIVES BACK, whatever delay cuts
// come before and after it.
func TestWhatALossOrAStallFoundIsTheMostGivenBack(t *testing.T) {
	t.Parallel()

	for name, other := range map[string]struct {
		cause Cause
		v     verdict
	}{
		"a loss":  {CauseLoss, verdict{}},
		"a stall": {CauseDelay, verdict{gateway: gatewayRound{confirmed: true}}},
	} {
		c := proven(true, true)
		c.rise = &rise{before: [2]float64{0, 84}}
		down := [2]bool{false, true}
		cut := func(cause Cause, v verdict, to float64) {
			was := [2]float64{0, c.Down.Limit}
			c.Down.Limit, c.Down.lastCause = to, cause
			c.noteCuts(at(0), v, was, [2]float64{0, to}, down)
		}

		cut(CauseDelay, verdict{}, 60)
		cut(other.cause, other.v, 50)
		cut(CauseDelay, verdict{}, 45)
		c.read(at(0), readPath, "", false)

		if c.Down.Limit != 50 {
			t.Errorf("%s found 50 between two cuts, and a longer path gave back %.1f", name, c.Down.Limit)
		}
	}
}

// A LINE FOUND WHILE A DRIFT IS UNDER WAY IS ITS END: a loss, or this host's own queue,
// says how far it may go, and a drift never passes it.
func TestADriftGoesNoFurtherThanALineFoundSince(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for name, tc := range map[string]struct {
		limit, moving float64
		signs         []stretch
		to            float64
	}{
		"a loss under where it began":   {40, 30, []stretch{{rounds: 8, lost: true}}, 0},
		"a loss past where it began":    {12, 30, []stretch{{rounds: 8, lost: true}}, 27},
		"a queue under where it began":  {40, 30, []stretch{{rounds: 8, path: 40 * ms, router: 40 * ms}, {rounds: drainRounds + 2}}, 0},
		"a queue past where it began":   {12, 30, []stretch{{rounds: 8, path: 40 * ms, router: 40 * ms}, {rounds: drainRounds + 2}}, 27},
		"a queue, and the host is done": {12, 30, []stretch{{rounds: 8, path: 40 * ms, router: 40 * ms}, {rounds: quietRounds, up: 0.3}}, 27},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newStandingRig()
			r.c.Down.Limit, r.c.Down.Rate = tc.limit, 0.9*tc.limit
			r.c.Down.startDrift(84, at(r.n))

			for r.c.Down.Limit < tc.moving {
				r.run(stretch{rounds: 1})
			}

			r.c.Down.Rate = max(r.c.Down.Rate, tc.moving)

			for _, s := range tc.signs {
				if s.up == 0 {
					s.down = tc.moving
				}

				r.run(s)
			}

			if got := r.c.Down.drift.To; math.Abs(got-tc.to) > 0.5 {
				t.Errorf("the line at %.1f drifts to %.1f, want %.1f", r.c.Down.Limit, got, tc.to)
			}

			if r.c.Down.drift.To > 0 && r.c.Down.drift.From > r.c.Down.Limit {
				t.Errorf("it would fall back to %.1f from %.1f", r.c.Down.drift.From, r.c.Down.Limit)
			}
		})
	}
}

// WHAT A PROBE CARRIED IS PROVED, and a drift falls back to it and no lower.
func TestADriftFallsBackToWhatAProbeCarried(t *testing.T) {
	t.Parallel()

	r := drifting()
	r.c.Down.drift.Until = at(r.n + 60*minute)
	r.c.Down.Rate = 0.9 * 12

	for range 4 * minute {
		r.run(stretch{rounds: 1, down: r.c.Down.Rate})
	}

	r.run(stretch{rounds: 30})

	carried := r.c.Down.Limit
	if carried <= 13 || r.c.Down.drifted() {
		t.Fatalf("the probes carried the line to %.1f, drifted %v; this needs it raised and proved", carried, r.c.Down.drifted())
	}

	r.run(stretch{rounds: 6, path: 10 * time.Millisecond})

	if r.c.Down.Limit != carried {
		t.Errorf("a line carried at %.1f fell back to %.1f", carried, r.c.Down.Limit)
	}
}

// EITHER DIRECTION'S DRIFT, AND THE GATEWAY'S RISE, are held to half of Bloat.
func TestADriftFallsBackOnHalfTheRiseWhoeverShowsIt(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	r := newStandingRig()
	r.c.Up.Limit, r.c.Up.Rate = 6, 5
	r.c.Up.startDrift(35, at(r.n))
	r.run(stretch{rounds: 10 * minute})

	if r.c.Up.Limit < 8 {
		t.Fatalf("the upload is at %.1f; this needs it drifted", r.c.Up.Limit)
	}

	r.run(stretch{rounds: 6, path: 10 * ms})

	if r.c.Up.Limit != 6 {
		t.Errorf("10 ms left the upload at %.1f, want the 6 it began at", r.c.Up.Limit)
	}

	r = drifting()
	r.run(stretch{rounds: 10 * minute})
	r.run(stretch{rounds: 8, gateway: 10 * ms})

	if r.c.Down.Limit != 12 {
		t.Errorf("a gateway 10 ms up left the download at %.1f, want 12", r.c.Down.Limit)
	}
}

// ONE DRIFT AT A TIME: a second rise nobody could read neither shortens its hold nor
// moves its end.
func TestASecondUnreadRiseLeavesTheDriftAsItIs(t *testing.T) {
	t.Parallel()

	d := Direction{Limit: 20}
	d.drift = drift{To: 84, From: 12, Hold: time.Hour, Until: at(7000)}
	was := d.drift
	d.startDrift(50, at(0))

	if d.drift != was {
		t.Errorf("the drift is %+v, was %+v", d.drift, was)
	}
}

// A QUEUE IS WAITED OUT EVEN BEFORE A DRIFT HAS MOVED, five minutes and never doubled.
func TestADriftWaitsOutAQueueItHasNotMovedIn(t *testing.T) {
	t.Parallel()

	r := drifting()
	r.run(stretch{rounds: 10, path: 40 * time.Millisecond})
	stopped := r.n

	for r.c.Down.Limit == 12 && r.n < stopped+90*minute {
		r.run(stretch{rounds: 1})
	}

	if held := at(r.n).Sub(at(stopped)); held < driftHold-5*time.Second || held > driftHold+15*time.Second || r.c.Down.drift.Hold != driftHold {
		t.Errorf("the line was held %v with the next hold %v, want both %v", held, r.c.Down.drift.Hold, driftHold)
	}
}

// AN UNREAD RISE STAYS OPEN, on the baselines it began with. A ROUTER WHOSE ADDRESS
// CHANGED AND CAME BACK IN THE MIDDLE OF A NEIGHBOUR'S QUEUE has the queue in its new
// baseline, and must not be read as never having risen. Through the stepper, which is
// what forgets it.
func TestARouterThatFlapsInAQueueIsNotReadAsUnrisen(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	p := &fakeProber{reflectors: three, rtt: func(round int) map[string]time.Duration {
		answers := idle()
		if round >= 21 {
			for r := range answers {
				answers[r] += 40 * ms
			}
		}

		return answers
	}, router: func(round int) (string, time.Duration, bool) {
		switch {
		case round%routerEvery != 0:
			return "", 0, false
		case round == 40:
			return "192.0.2.2", 41 * ms, true
		case round >= 21:
			return testRouter, 41 * ms, true
		}

		return testRouter, ms, true
	}}
	r := newRig(t, p, 0.2)
	r.controller.proof = proof{Router: testRouter, Up: r.clock, Down: r.clock}
	r.run(20 * minute)

	reads := 0

	for _, rec := range r.log.list {
		if rec.Message == "read a rise in the line's delay that lasted" {
			reads++

			if as := attrs(rec)["as"].String(); as != readUnsure {
				t.Errorf("a neighbour's queue is read as %q", as)
			}
		}
	}

	if reads != 1 {
		t.Errorf("one standing queue was read %d times", reads)
	}
}

// NOR ONE MEASURED FIRST IN A QUEUE, as after a restart in the middle of a neighbour's:
// a lull shorter than its baseline takes to be heard, whichever round it starts in, and
// a queue too low to be a rise.
func TestARouterFirstMeasuredInAQueueIsNotReadAsUnrisen(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for before := 40; before < 42; before++ {
		for lull := range 6 {
			r := &standingRig{c: proven(true, true)}
			r.run(stretch{rounds: before, path: 20 * ms, router: 20 * ms})
			r.run(stretch{rounds: lull})
			r.run(stretch{rounds: quietRounds + 10, path: 20 * ms, router: 20 * ms})

			if got := r.c.reading.what; got == readPath || lull > 0 && got != readUnsure {
				t.Errorf("%d rounds and a lull of %d: read as %q because %q", before, lull, got, r.c.reading.why)
			}
		}
	}

	r := newStandingRig()
	r.run(stretch{rounds: 1, who: "192.0.2.2"})
	r.router = Delays{}
	r.run(stretch{rounds: 60, path: 7 * ms, router: 7 * ms})
	r.run(stretch{rounds: 8, down: 60, path: 17 * ms, router: 17 * ms})
	r.run(stretch{rounds: quietRounds, path: 10 * ms, router: 10 * ms})

	if got := r.c.reading; got.what != readUnsure {
		t.Errorf("a neighbour's 10 ms is read as %q because %q", got.what, got.why)
	}
}

// LIGHT TRAFFIC IN A NEIGHBOUR'S BURST SAYS NOTHING OF THE LINE: the drift falls back and
// waits, and then goes on to where it was going. Nor does it prove a router.
func TestLightTrafficInANeighboursBurstEndsNoDrift(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for name, burst := range map[string]stretch{
		"a queue":      {rounds: 16, down: 14, path: 10 * ms, router: 10 * ms},
		"a long queue": {rounds: 16, down: 14, path: 40 * ms, router: 40 * ms},
		"a loss":       {rounds: 16, down: 14, lost: true},
	} {
		r := drifting()
		for r.c.Down.Limit < 40 {
			r.run(stretch{rounds: 1})
		}

		r.c.Down.Rate = 36
		r.run(stretch{rounds: 4, down: 14})
		r.run(burst)
		r.run(stretch{rounds: drainRounds + 2, down: 14})
		r.run(stretch{rounds: quietRounds})

		if d := r.c.Down; d.Limit > 14 || d.drift.To != 84 {
			t.Errorf("%s: the line is at %.1f, drifting to %.1f; want it fallen back and still going to 84", name, d.Limit, d.drift.To)
		}
	}

	r := newStandingRig()
	r.c.proof = proof{}

	r.c.Down.Limit, r.c.Down.Rate = 84, 75

	// THE RATE STAYS LOW FROM ONE BURST TO THE NEXT, as light traffic leaves it.
	for range 3 {
		r.run(stretch{rounds: 8, down: 14, path: 40 * ms, router: 40 * ms})
		r.run(stretch{rounds: drainRounds + 2, down: 14})
	}

	if !r.c.proof.Down.IsZero() {
		t.Errorf("a neighbour's queue beside 14 of 75 Mbit/s proved the router: %+v", r.c.proof)
	}
}

// WHAT THE LINE CARRIED CLEAR WHILE IT DRIFTED IS PROVED, and no fall goes under it.
func TestADriftFallsBackToWhatWasCarriedInIt(t *testing.T) {
	t.Parallel()

	r := drifting()
	for r.c.Down.Limit < 40 {
		r.run(stretch{rounds: 1, down: min(30, r.c.Down.Limit)})
	}

	r.run(stretch{rounds: 6, path: 10 * time.Millisecond})

	if got := r.c.Down.Limit; got < 29.9 || got > 30.1 {
		t.Errorf("a line that carried 30 fell back to %.1f", got)
	}
}

// A QUEUE ON TOP OF A RISE NOBODY COULD READ IS A LINE FOUND, though the rise is a longer
// path after all: what it had been before is not given back past it.
func TestAQueueOnTopOfAnUnreadRiseFindsTheLine(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	r := newStandingRig()
	r.c.proof = proof{}
	r.run(stretch{rounds: 8, down: 60, path: 40 * ms})
	r.run(stretch{rounds: quietRounds, path: 40 * ms})

	if r.c.rise == nil || !r.c.rise.told || r.c.Down.drift.To != 84 {
		t.Fatalf("read as %q, drifting to %.1f; this needs it unread and open", r.c.reading.what, r.c.Down.drift.To)
	}

	r.run(stretch{rounds: 6 * minute, path: 40 * ms})
	r.c.Down.Rate = 33
	r.run(stretch{rounds: 8, down: 30, path: 80 * ms})

	if d := r.c.Down; d.Limit > 30 || d.drift.To != 0 || r.c.rise == nil {
		t.Fatalf("the line is at %.1f, drifting to %.1f, the rise open %v", d.Limit, d.drift.To, r.c.rise != nil)
	}

	r.c.proof = proof{Router: testRouter, Up: at(r.n), Down: at(r.n)}
	r.run(stretch{rounds: quietRounds, path: 40 * ms})

	if r.c.reading.what != readPath || r.c.Down.Limit > 30 {
		t.Errorf("read as %q with the line at %.1f, want a longer path and no more than the 30 a queue found",
			r.c.reading.what, r.c.Down.Limit)
	}
}

// BURSTS THAT NEVER LET IT END do not keep an unread rise open for ever.
func TestAnUnreadRiseClosesAfterAnHour(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	r := newStandingRig()
	r.run(stretch{rounds: 8, path: 40 * ms, router: 40 * ms})
	opened := r.c.rise

	for i := range 65 * minute / 16 {
		if i == 55*minute/16 && r.c.rise != opened {
			t.Error("the rise closed within 55 minutes")
		}

		r.run(stretch{rounds: 12, path: 40 * ms, router: 40 * ms})
		r.run(stretch{rounds: 4})
	}

	if opened == nil || r.c.rise == opened {
		t.Error("the rise is still open after 65 minutes")
	}
}

// A GATEWAY THAT STALLS WITHOUT ANSWERING says as little for the router as one seen to.
func TestAGatewayGoneQuietProvesNoRouter(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	r := newStandingRig()
	r.c.proof = proof{}

	for range 3 {
		r.run(stretch{rounds: 8, down: 60, path: 40 * ms, router: 40 * ms, noGateway: true})
		r.run(stretch{rounds: quietRounds})
	}

	if !r.c.proof.Down.IsZero() {
		t.Errorf("the router is proved: %+v", r.c.proof)
	}
}

// A HOLD FROM A CLOCK SINCE SET BACK ENDS, no later than a whole hold from now.
func TestAResumedHoldEnds(t *testing.T) {
	t.Parallel()

	d := NewDirection(100)
	rate := learnedRate{Rate: 11, Limit: 12, Drift: &drift{To: 84, From: 12, Hold: driftHold, Until: time.Now().AddDate(0, 3, 0)}}
	rate.resume(&d, 0.9, DefaultParams(), 0)

	if left := time.Until(d.drift.Until); d.drift.To != 84 || left > driftHold {
		t.Errorf("the drift is %+v, held for %v", d.drift, left)
	}
}

// A FALL BACK WITH NO CUT IS SAID, and the climb before it is not a command a tick.
func TestTheRunSaysALineFellBackAndTellsTcSeldom(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	p := &fakeProber{reflectors: three, rtt: func(round int) map[string]time.Duration {
		answers := idle()
		if round >= 10*minute {
			for r := range answers {
				answers[r] += 10 * ms
			}
		}

		return answers
	}}
	r := newRig(t, p, 0.2)
	r.controller.Down.Max, r.controller.Down.Limit, r.controller.Down.Rate = 100, 12, 10.8
	r.controller.Down.startDrift(84, r.clock)

	for range 10 * minute {
		r.downMbit = r.controller.Down.Rate
		r.run(1)
	}

	if len(r.sets) == 0 || len(r.sets) > 40 {
		t.Errorf("tc was told %d times in ten minutes of drift, want about one every two percent", len(r.sets))
	}

	r.downMbit = 0.2
	r.run(6)

	for _, rec := range r.log.list {
		if strings.Contains(rec.Message, "fell back to where it began") {
			if got := attrs(rec)["down_limit_mbit"]; got.Kind() != slog.KindFloat64 || got.Float64() >= 19 {
				t.Errorf("it fell back to %v", got)
			}

			if _, up := attrs(rec)["up_limit_mbit"]; up {
				t.Error("the upload is said to have fallen back too")
			}

			return
		}
	}

	t.Error("the fall back was not said")
}

// A PATH THAT GREW AND NARROWED AT ONCE gives back no more than the queue on top of it
// found.
func TestALongerPathGivesBackNoMoreThanAQueueOnItFound(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	r := newStandingRig()
	r.run(stretch{rounds: 8, down: 60, path: 17 * ms})
	r.run(stretch{rounds: 14, down: 30, path: 57 * ms, router: 40 * ms})

	found := r.c.Down.Limit
	if found > 40 {
		t.Fatalf("the queue left the line at %.1f; this needs it found near 30", found)
	}

	r.run(stretch{rounds: quietRounds, path: 17 * ms})

	if r.c.reading.what != readPath || r.c.Down.Limit != found {
		t.Errorf("read as %q, the line went from %.1f to %.1f", r.c.reading.what, found, r.c.Down.Limit)
	}
}

// A QUEUE THAT OUTLIVED THE CUTS FOR IT IS SOMEBODY ELSE'S, and ends no drift.
func TestAQueueThatOutlivedItsCutsEndsNoDrift(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	r := drifting()
	r.run(stretch{rounds: 80, down: 11, path: 40 * ms, router: 40 * ms})
	r.run(stretch{rounds: drainRounds + 2, down: 11})

	if d := r.c.Down; r.c.rise != nil || d.drift.To != 84 || d.drift.From > d.Limit {
		t.Errorf("the rise is open %v and the line at %.1f drifts from %.1f to %.1f, want it still going to 84",
			r.c.rise != nil, d.Limit, d.drift.From, d.drift.To)
	}
}

// A QUEUE THAT CAME UP SLOWLY still has a router measured before it.
func TestARampKeepsTheRouterMeasuredBeforeIt(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	r := newStandingRig()
	r.run(stretch{rounds: 3, path: 6 * ms, router: 6 * ms})
	r.run(stretch{rounds: 8, down: 60, path: 40 * ms, router: 40 * ms})

	if r.c.rise == nil || r.c.rise.router != testRouter || r.c.rise.routerBase > 2*ms {
		t.Errorf("the rise is %+v, want one with the router at 1ms", r.c.rise)
	}
}

// WHAT A DIRECTION WAS LET THROUGH is the line it had before the rise, however low a cut
// has left its rate since, and where a drift began rather than where it has got to.
func TestWhatADirectionWasLetIsItsLineBeforeTheRise(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		d    Direction
		rise *rise
		want float64
	}{
		"a rate a cut left low":         {Direction{opened: 19, Limit: 14}, &rise{before: [2]float64{0, 84}}, 75.6},
		"a rate past the line":          {Direction{opened: 90, Limit: 84}, &rise{before: [2]float64{0, 84}}, 90},
		"a line that is drifting":       {Direction{opened: 11, Limit: 40, drift: drift{From: 12, To: 84}}, &rise{before: [2]float64{0, 40}}, 11},
		"no line and no rise under way": {Direction{opened: 30}, nil, 30},
	} {
		c := proven(true, true)
		c.Down, c.rise = tc.d, tc.rise

		if got := c.let(1, &c.Down); got < tc.want-0.01 || got > tc.want+0.01 {
			t.Errorf("%s: it was let %.1f, want %.1f", name, got, tc.want)
		}
	}
}

// showed is one queue for prove: whose router, when, and what it did.
type showed struct {
	router       string
	at           time.Time
	answers      int
	cut, neither bool
	told         bool
}

// A ROUTER IS PROVED BY TWO QUEUES THIS HOST WAS CUT FOR, three answers between them, at
// one address and within three days.
func TestWhatTwoQueuesMustShowToProveARouter(t *testing.T) {
	t.Parallel()

	const day = 24 * 60 * minute

	own := showed{router: testRouter, at: at(0), answers: 2, cut: true}
	with := func(change func(*showed)) []showed {
		changed := own
		change(&changed)

		return []showed{changed, changed}
	}

	for name, tc := range map[string]struct {
		queues []showed
		want   bool
	}{
		"both":                 {[]showed{own, own}, true},
		"no cut on the delay":  {with(func(q *showed) { q.cut = false }), false},
		"two answers in all":   {with(func(q *showed) { q.answers = 1 }), false},
		"as often when quiet":  {with(func(q *showed) { q.neither = true }), false},
		"unread before":        {with(func(q *showed) { q.told = true }), false},
		"another router":       {[]showed{{router: "192.0.2.9", at: at(0), answers: 2, cut: true}, own}, false},
		"more than three days": {[]showed{own, {router: testRouter, at: at(3*day + 1), answers: 2, cut: true}}, false},
		"three days":           {[]showed{own, {router: testRouter, at: at(3 * day), answers: 2, cut: true}}, true},
	} {
		c := proven(true, false)

		for _, q := range tc.queues {
			c.Down.delay = account{Quiet: 7200, Busy: 100, BusyHits: 50}
			if q.neither {
				c.Down.delay.QuietHits = 3600
			}

			c.rise = &rise{router: q.router, cut: [2]bool{false, q.cut}, showed: [2]int{0, q.answers}, rose: [2]int{0, q.answers}, told: q.told}
			c.read(q.at, readOwn, "", true)
		}

		if got := c.proof.Router == testRouter && !c.proof.Down.IsZero(); got != tc.want {
			t.Errorf("%s: proved %v, want %v: %+v", name, got, tc.want, c.proof)
		}
	}
}

// AND HELD FOR THREE DAYS, never from a time that has not come.
func TestAProofHoldsForThreeDays(t *testing.T) {
	t.Parallel()

	now := time.Unix(10_000_000, 0)

	for name, tc := range map[string]struct {
		up, down time.Duration
		want     bool
	}{
		"now": {0, 0, true}, "three days": {proofAge, proofAge, true}, "past them": {0, proofAge + 1, false},
		"up past them": {proofAge + 1, 0, false}, "not yet": {0, -time.Second, false},
	} {
		p := proof{Router: testRouter, Up: now.Add(-tc.up), Down: now.Add(-tc.down)}
		if got := p.holds(testRouter, now); got != tc.want {
			t.Errorf("%s: it holds %v, want %v", name, got, tc.want)
		}
	}
}

// A ROUND SHOWS THE ROUTER IN ONE DIRECTION'S QUEUE only with that direction filling its
// line, alone, and the gateway not standing up.
func TestARoundShowsTheRouterOnlyInOneDirectionsQueue(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for name, tc := range map[string]struct {
		up, down float64
		delay    time.Duration
		gateway  Sample
		want     [2]int
	}{
		"a download":             {1, 60, 40 * ms, Sample{}, [2]int{0, 1}},
		"part of a line":         {1, 50, 40 * ms, Sample{}, [2]int{}},
		"both ways":              {35, 60, 40 * ms, Sample{}, [2]int{}},
		"less than a queue":      {1, 60, 14 * ms, Sample{}, [2]int{}},
		"a gateway a little up":  {1, 60, 40 * ms, Sample{Delay: 10 * ms, DelayKnown: true, Baselines: map[string]time.Duration{"g": ms}}, [2]int{}},
		"a gateway gone quiet":   {1, 60, 40 * ms, Sample{Baselines: map[string]time.Duration{"g": ms}}, [2]int{}},
		"a gateway where it was": {1, 60, 40 * ms, Sample{DelayKnown: true, Baselines: map[string]time.Duration{"g": ms}}, [2]int{0, 1}},
	} {
		c := proven(true, false)
		c.Up.opened, c.Down.opened = 36, 75
		c.rise = &rise{router: testRouter, routerBase: ms, before: [2]float64{40, 84}}
		o := Observation{RouterAddr: testRouter, Gateway: tc.gateway,
			Router: Sample{RoundTrips: map[string]time.Duration{testRouter: 41 * ms}}}

		c.witness(c.rise, o, tc.delay, true, [2]float64{tc.up, tc.down})

		if c.rise.showed != tc.want || c.rise.rose != tc.want {
			t.Errorf("%s: shown %v and risen %v, want %v", name, c.rise.showed, c.rise.rose, tc.want)
		}
	}
}

// NOBODY ANSWERING IS NOT A LINE THAT DRAINED.
func TestAHostInTheDarkHasNotDrainedItsQueue(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	r := newStandingRig()
	r.run(stretch{rounds: 8, down: 60, path: 40 * ms, router: 40 * ms})
	r.run(stretch{rounds: 2 * drainRounds, down: 20, blind: true})

	if r.c.rise == nil || r.c.reading.what != "" {
		t.Errorf("the rise is open %v, read as %q because %q", r.c.rise != nil, r.c.reading.what, r.c.reading.why)
	}
}

// A RISE NO CUT WAS TAKEN IN FOUND NOTHING, and is not worth a line in the journal.
func TestARiseWithNoCutThatWentIsNotSaid(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	r := newStandingRig()
	r.run(stretch{rounds: 8, down: 9, path: 40 * ms, router: 40 * ms})

	if r.c.rise == nil {
		t.Fatal("no rise opened")
	}

	r.run(stretch{rounds: drainRounds + 2, down: 12})

	if r.c.rise != nil || r.c.reading.what != "" {
		t.Errorf("the rise is open %v, read as %q", r.c.rise != nil, r.c.reading.what)
	}
}

// AN UNREAD RISE THE LIVE BASELINES HAVE FOLLOWED IS OVER: from there on it shows nothing.
func TestAnUnreadRiseTheBaselinesFollowedCloses(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	r := newStandingRig()
	r.c.proof = proof{}
	r.longer(2*minute, stretch{})

	if r.c.rise == nil || !r.c.rise.told {
		t.Fatalf("read as %q; this needs it unread and open", r.c.reading.what)
	}

	r.run(stretch{rounds: 10 * minute, path: 17 * ms})

	if r.c.rise != nil {
		t.Error("the rise is still open after twelve minutes of the longer path")
	}
}

// ONLY A REFLECTOR THAT ANSWERED HALF THE QUIET MINUTE IS MEASURED BY IT.
func TestALongerPathMovesOnlyWellMeasuredBaselines(t *testing.T) {
	t.Parallel()

	c := proven(true, true)
	c.rise = &rise{quiet: quietMinute{
		floor:   map[string]time.Duration{"a": 24 * time.Millisecond, "b": 90 * time.Millisecond},
		answers: map[string]int{"a": quietRounds, "b": 10},
	}}
	c.read(at(0), readPath, "", true)

	if _, thin := c.Rebase["b"]; thin || c.Rebase["a"] != 24*time.Millisecond {
		t.Errorf("the baselines moved to %v, want a's alone", c.Rebase)
	}
}

// A LINE NOBODY KNEW BEFORE is not forgotten when a queue on the longer path found it.
func TestALongerPathKeepsTheFirstLineAQueueOnItFound(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	r := newStandingRig()
	r.c.Down.Limit = 0
	r.run(stretch{rounds: 8, down: 60, path: 17 * ms})
	r.run(stretch{rounds: 14, down: 30, path: 57 * ms, router: 40 * ms})

	found := r.c.Down.Limit
	r.run(stretch{rounds: quietRounds, path: 17 * ms})

	if r.c.reading.what != readPath || found == 0 || r.c.Down.Limit != found {
		t.Errorf("read as %q, the line went from %.1f to %.1f", r.c.reading.what, found, r.c.Down.Limit)
	}
}

// THIS HOST'S OWN QUEUE ENDS THE DRIFT WHERE ITS CUTS LOWERED THE LINE, however high the
// first of them found it.
func TestAnOwnQueueThatLoweredTheLineEndsItsDrift(t *testing.T) {
	t.Parallel()

	c := proven(true, true)
	c.Down.Limit, c.Down.drift = 30, drift{From: 30, To: 84, Hold: driftHold}
	c.rise = &rise{cut: [2]bool{false, true}, lowered: [2]bool{false, true}, found: [2]float64{0, 60}}
	c.read(at(0), readOwn, "", true)

	if c.Down.drift.To != 0 {
		t.Errorf("the line still drifts to %.1f", c.Down.drift.To)
	}
}

// AN UPLOAD OF ACKNOWLEDGEMENTS FINDS NO LINE, whatever share of its own it is.
func TestAcknowledgementsEndNoDrift(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ down, want float64 }{
		"beside a download": {300, 40}, "alone": {1, 0.9 * 12},
	} {
		c := proven(true, true)
		c.Up.Limit, c.Up.opened, c.Up.lastCause = 5, 12, CauseLoss
		c.Up.drift = drift{From: 5, To: 40, Hold: driftHold}
		c.noteCuts(at(0), verdict{}, [2]float64{5, 84}, [2]float64{12, tc.down}, [2]bool{true, false})

		if got := c.Up.drift.To; math.Abs(got-tc.want) > 0.01 {
			t.Errorf("%s: the line drifts to %.1f, want %.1f", name, got, tc.want)
		}
	}
}

// A DRIFT WAITS TEN CLEAR SECONDS, which stray lost probes do not begin again once they
// have passed, and a delay does.
func TestADriftWaitsTenClearSeconds(t *testing.T) {
	t.Parallel()

	r := drifting()
	r.run(stretch{rounds: drainRounds - 1})

	if r.c.Down.Limit != 12 {
		t.Fatalf("it had moved to %.2f after %d rounds", r.c.Down.Limit, drainRounds-1)
	}

	r.run(stretch{rounds: 1})

	if r.c.Down.Limit <= 12 {
		t.Fatal("it had not moved after ten clear seconds")
	}

	for name, tc := range map[string]struct {
		calm, want int
		delay      time.Duration
	}{
		"a lost probe early": {5, 0, 0}, "a lost probe later": {drainRounds, drainRounds, 0},
		"a delay later": {drainRounds, 0, 10 * time.Millisecond},
	} {
		c := drifting().c
		c.Down.drift.calm = tc.calm
		c.driftBack(Observation{At: at(100), Sample: Sample{Delay: tc.delay, DelayKnown: true}}, verdict{}, [2]float64{})

		if got := c.Down.drift.calm; got != tc.want {
			t.Errorf("%s: %d calm rounds, want %d", name, got, tc.want)
		}
	}
}

// NOR DOES IT BEGIN IN HALF A QUEUE, or prove more than the line it stood at, and it takes
// the rate down with it when it falls back though nothing is cut.
func TestADriftMovesOnlyOverWhatIsClear(t *testing.T) {
	t.Parallel()

	r := drifting()

	// EVERY ROUND, since a line that had moved would fall back by the next.
	for range 2 * drainRounds {
		r.run(stretch{rounds: 1, path: 10 * time.Millisecond})

		if r.c.Down.Limit != 12 {
			t.Fatalf("the line moved to %.2f with 10 ms standing", r.c.Down.Limit)
		}
	}

	r = drifting()
	r.c.Down.drift.Until = at(100_000)
	r.run(stretch{rounds: 2 * drainRounds, down: 30})

	if d := r.c.Down; d.drift.From > d.Limit {
		t.Errorf("it would fall back to %.1f, over the line at %.1f", d.drift.From, d.Limit)
	}

	c := drifting().c
	c.Down.Limit, c.Down.Rate = 40, 36
	c.driftBack(Observation{At: at(100)}, verdict{onDelay: true}, [2]float64{})

	if c.Down.Limit != 12 || c.Down.Rate > 12 {
		t.Errorf("fallen back to %.1f with the rate at %.1f", c.Down.Limit, c.Down.Rate)
	}
}

// WITH NO CEILING CONFIGURED A LINE STANDS LOW against what it is drifting back to, and
// after an hour of it.
func TestAnUncappedLineStandsLowAgainstItsDrift(t *testing.T) {
	t.Parallel()

	c := drifting().c
	c.Down.Capped = false
	c.noteLow(at(0))

	if _, low := c.Down.lowFor(at(60*minute - 1)); low {
		t.Error("it is said to stand low within the hour")
	}

	if _, low := c.Down.lowFor(at(60 * minute)); !low {
		t.Error("a line at 12 drifting to 84 is not said to stand low after an hour")
	}
}

// A LINE THE OPEN RISE DID NOT LOWER has nothing to come back to after a restart.
func TestARestartGivesNoDriftToALineTheRiseLeft(t *testing.T) {
	t.Parallel()

	for _, lowered := range []bool{false, true} {
		c := proven(true, true)
		c.Down.Limit = 30
		c.rise = &rise{peak: [2]float64{0, 50}, lowered: [2]bool{false, lowered}}

		if got := c.pendingDrift(1, at(0)).To > 0; got != lowered {
			t.Errorf("lowered %v: a drift is recorded %v", lowered, got)
		}
	}
}

// A ROUTER AT ANOTHER ADDRESS IS MEASURED AFRESH, one that says nothing when asked keeps
// what it had, and a round that did not ask says nothing.
func TestARouterIsMeasuredAtTheAddressThatAnswered(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	type answer struct {
		addr  string
		rtt   time.Duration
		asked bool
	}

	answers := []answer{
		{testRouter, 5 * ms, true}, {"", 0, false}, {"", 0, true},
		{"192.0.2.2", 9 * ms, true}, {testRouter, 30 * ms, true},
	}
	p := &fakeProber{reflectors: three, router: func(round int) (string, time.Duration, bool) {
		a := answers[round]

		return a.addr, a.rtt, a.asked
	}}
	s := newRig(t, p, 0.2).st

	for i, want := range []time.Duration{5 * ms, 5 * ms, 5 * ms, 9 * ms, 30 * ms} {
		p.round = i + 1
		got := s.observeRouter()

		if base := s.router.baseline[s.routerAddr]; base != want {
			t.Errorf("answer %d: the router at %s stands at %s, want %s", i, s.routerAddr, base, want)
		}

		// A FIRST ANSWER IS A BASELINE, not a round trip judged against one.
		if len(got.RoundTrips) != 0 {
			t.Errorf("answer %d: the round reports %v", i, got.RoundTrips)
		}
	}
}

// A ROUND THAT MEASURED NOTHING DOES NOT END A QUEUE on top of an unread rise: what the
// host was let through is still what it was before that queue.
func TestAnUnmeasuredRoundKeepsWhatTheHostWasLet(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	r := newStandingRig()
	r.c.proof = proof{}
	r.run(stretch{rounds: 8, down: 60, path: 40 * ms})
	r.run(stretch{rounds: quietRounds, path: 40 * ms})
	r.c.Down.Rate = 50
	r.run(stretch{rounds: 8, down: 14, path: 80 * ms})

	let := r.c.Down.opened
	r.run(stretch{rounds: 2, down: 14, path: 80 * ms, blind: true})

	if r.c.rise == nil || !r.c.rise.told || r.c.Down.Rate >= let || r.c.Down.opened != let {
		t.Errorf("it was let %.1f and then %.1f, the rate at %.1f", let, r.c.Down.opened, r.c.Down.Rate)
	}
}

// THE ROUTER IS TAKEN FROM A CALM ROUND BY WHAT THE REFLECTORS SHOWED IN IT, not by
// baselines that had yet to follow: the first round of a lull is one, and a round in a
// queue its baselines had already followed is not.
func TestACalmRoundIsJudgedByWhatItMeasured(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	for name, tc := range map[string]struct {
		trip, baseline time.Duration
		want           string
	}{
		"a lull's first round":       {7 * ms, 27 * ms, testRouter},
		"a queue long since in them": {27 * ms, 27 * ms, ""},
	} {
		c := proven(true, true)
		one := func(d time.Duration) map[string]time.Duration { return map[string]time.Duration{"a": d} }
		probes := []Probe{{Reflector: "a"}}

		c.noteRouter(Observation{RouterAddr: testRouter,
			Sample: Sample{DelayKnown: true, RoundTrips: one(tc.trip), Baselines: one(tc.baseline), Probes: probes},
			Router: Sample{RoundTrips: map[string]time.Duration{testRouter: ms}, Baselines: map[string]time.Duration{testRouter: ms}}})

		if got := c.newRise(Observation{Sample: Sample{Baselines: one(7 * ms), Probes: probes}}).router; got != tc.want {
			t.Errorf("%s: the rise has router %q, want %q", name, got, tc.want)
		}
	}
}
