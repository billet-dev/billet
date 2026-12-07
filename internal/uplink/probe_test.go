package uplink

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strconv"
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
	// apart, to within a round.
	every := int(p.ProbeEvery / Tick)
	want := []int{3 * every, 5 * every, 9 * every, 17 * every, 17 * every}
	if len(starts) < len(want)+1 {
		t.Fatalf("fifteen minutes at a line that carried no more probed %d times, want at least %d: it "+
			"stopped probing", len(starts), len(want)+1)
	}
	for k, gap := range want {
		if got := starts[k+1] - starts[k]; got < gap || got > gap+1 {
			t.Errorf("probe %d came %d rounds after the one before, want %d", k+2, got, gap)
		}
	}

	// SO ABOVE THE LINE ABOUT ONE ROUND IN SEVENTEEN once the wait is longest.
	if share := float64(above) / float64(len(rates)); share > 0.1 {
		t.Errorf("the rate stood above a line that carried no more in %.1f%% of the rounds, want at most 10%%",
			100*share)
	}
}

// A PROBE THE LINE CARRIED, OR A CUT, ENDS THE DOUBLING: the next probe after
// either waits ProbeEvery again.
func TestACarriedProbeOrACutEndsTheDoubling(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	every := int(p.ProbeEvery / Tick)

	for _, c := range []struct {
		name  string
		reset func(t *testing.T, c *Controller, n int)
	}{
		{"a probe the line carried", func(t *testing.T, c *Controller, n int) {
			t.Helper()

			// THE LINE CARRIES THE NEXT PROBE: what moves follows the rate, past 400.
			for end := n + 17*every; n < end && c.Down.Limit == 400; n++ {
				c.Step(moving(n, 1, c.Down.Rate, time.Millisecond))
			}

			if c.Down.Limit == 400 {
				t.Fatal("the line carried nothing past 400: the case this is about did not arise")
			}
		}},
		{"a cut", func(t *testing.T, c *Controller, n int) {
			t.Helper()

			for end := n + 3; n < end; n++ {
				c.Step(moving(n, 5, 400, 30*time.Millisecond))
			}

			if c.Cause == CauseNone {
				t.Fatal("a full queue under the download did not cut it: the case this is about did not arise")
			}
		}},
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

			c.reset(t, ctl, n)
			if ctl.Down.uncarried != 0 {
				t.Errorf("after %s the doubling stands at %d, want 0", c.name, ctl.Down.uncarried)
			}
		})
	}
}

// TRAFFIC CARRIED PAST THE LINE IN A CLEAR ROUND MOVES THE LINE UP, and the
// next probe goes one step past the new one: a download that follows CAKE's
// rate, the line carrying all of it, climbs as it did, ProbeRaise each
// ProbeEvery, never more than one step past what it has carried.
func TestTrafficCarriedPastTheLineMovesItUp(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	c := newController()
	c.Down.Rate, c.Down.Limit = 400, 400

	rounds := int(p.ProbeEvery / Tick)
	rates := carrying(c, 0, 4*rounds, func(rate float64) float64 { return rate })

	if c.Down.Limit <= 420 {
		t.Fatalf("forty seconds of a clear line carrying every probe left it at %.2f from 400", c.Down.Limit)
	}
	for i, rate := range rates {
		if i > 0 && rate < rates[i-1] {
			t.Errorf("round %d fell back from %.2f to %.2f though the line carried every probe", i,
				rates[i-1], rate)
		}
	}
	if top := c.Down.Limit*p.ProbeRaise + 0.5; c.Down.Rate > top {
		t.Errorf("the rate %.2f stands past one probe above the line it carried, %.2f", c.Down.Rate, top)
	}

	// AND NOT ON A ROUND THAT WAS NOT CLEAR: a queue the reflectors saw is no
	// proof the line carried anything.
	held := newController()
	held.Down.Rate, held.Down.Limit = 420, 400
	held.Step(moving(0, 1, 420, 20*time.Millisecond))
	if held.Down.Limit != 400 {
		t.Errorf("a round over Bloat moved the line from 400 to %.2f", held.Down.Limit)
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
	if last := rates[len(rates)-1]; last != 400 {
		t.Errorf("ProbeEvery after a probe nothing wanted the rate is %.2f, want the line's 400", last)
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

	// UNDER A CEILING BELOW THE LINE, the ceiling.
	under := newController()
	under.Down = Direction{Max: 80, Rate: 80, Limit: 87}
	under.Step(moving(0, 1, 50, time.Millisecond))
	if under.Down.Rate != 80 {
		t.Errorf("a rate at a ceiling of 80 under a line of 87 moved to %.2f", under.Down.Rate)
	}
}

// A SHAPED INTERFACE'S DOWNLOAD IS WHAT ITS INGRESS CAKE PASSED, the ifb's
// transmit counter, and what arrived on the interface is kept beside it for the
// log. An ifb whose counter cannot be read is an error, never the arrivals
// read in its place. Not parallel: sysNet is the package's.
func TestAShapedInterfacesDownloadIsWhatItsCAKEPassed(t *testing.T) {
	old := sysNet
	t.Cleanup(func() { sysNet = old })
	sysNet = t.TempDir()

	write := func(iface, name string, value uint64) {
		t.Helper()

		dir := filepath.Join(sysNet, iface, "statistics")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strconv.FormatUint(value, 10)+"\n"),
			0o600); err != nil {
			t.Fatal(err)
		}
	}

	write("eno2np1", "tx_bytes", 1000)
	write("eno2np1", "rx_bytes", 5200)

	if _, err := ReadShaped("eno2np1", "ifb-eno2np1"); err == nil {
		t.Fatal("an ifb with no counters read without an error")
	}

	write("ifb-eno2np1", "tx_bytes", 4300)
	write("ifb-eno2np1", "rx_bytes", 4400)

	c, err := ReadShaped("eno2np1", "ifb-eno2np1")
	if err != nil {
		t.Fatal(err)
	}
	if c != (Counters{Sent: 1000, Received: 4300, Arrived: 5200}) {
		t.Fatalf("read %+v, want what eno2np1 sent, what the ifb transmitted, and what eno2np1 received", c)
	}

	before := Counters{Sent: 500, Received: 4000, Arrived: 5000}
	if sent, received := c.Since(before); sent != 4000 || received != 2400 {
		t.Errorf("moved %d up and %d down, want 4000 and 2400 bits", sent, received)
	}
	if arrived := c.ArrivedSince(before); arrived != 1600 {
		t.Errorf("arrived %d bits, want 1600", arrived)
	}
	if arrived := c.ArrivedSince(Counters{Arrived: 6000}); arrived != 0 {
		t.Errorf("a counter that restarted arrived %d bits, want none", arrived)
	}

	// UNSHAPED, WHAT ARRIVED IS WHAT WAS RECEIVED.
	if plain, err := ReadCounters("eno2np1"); err != nil || plain.Arrived != 5200 || plain.Received != 5200 {
		t.Errorf("an unshaped read is %+v (%v), want received and arrived both 5200", plain, err)
	}
}

// THE RUN'S LOOP READS THE SHAPED COUNTERS, the ifb's beside the interface's:
// a loop reading the interface alone would judge the download by what arrived
// before CAKE dropped any, which every other test here feeds the controller
// directly and so cannot see.
func TestTheLoopReadsWhatTheIngressCAKEPassed(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "run.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	var reads []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "loop" {
			continue
		}

		ast.Inspect(fn, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if name := types.ExprString(call.Fun); name == "ReadShaped" || name == "ReadCounters" {
					reads = append(reads, types.ExprString(call))
				}
			}

			return true
		})
	}

	if len(reads) != 1 || reads[0] != "ReadShaped(iface, shaper.IFB())" {
		t.Errorf("loop reads its counters by %v, want only ReadShaped(iface, shaper.IFB())", reads)
	}
}

// A PROBE THE LINE IS CARRYING IS KEPT IN A ROUND THAT IS NOT CLEAR: what moves
// past the line is the extra carried, whatever the round's delay says, and
// only a cut takes the rate down then.
func TestAProbeBeingCarriedIsKeptInARoundThatIsNotClear(t *testing.T) {
	t.Parallel()

	p := DefaultParams()
	c := newController()
	c.Down.Rate, c.Down.Limit = 400, 400

	c.Step(moving(0, 1, 400, time.Millisecond))
	probe := c.Down.Rate
	if probe <= 400 {
		t.Fatalf("a clear round at the line probed nothing: %.2f", probe)
	}

	// PROBEEVERY LATER, ONE ROUND OVER BLOAT, NOT YET A FULL QUEUE, carrying the
	// probe past the line.
	n := int(p.ProbeEvery/Tick) + 1
	c.Step(moving(n, 1, probe-0.1, 20*time.Millisecond))
	if c.Down.Rate != probe {
		t.Errorf("a round over Bloat carrying %.2f past a line of 400 took the probe from %.2f to %.2f",
			probe-0.1, probe, c.Down.Rate)
	}
}

// A CLIMB THE LINE CARRIES IS ONE CAKE IS GIVEN, through the real stepper: the
// line moves up by what was carried, so the probe's top stands less than two
// percent above the rate, and only resting there gives it to CAKE.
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

	for range 5 * minute {
		// THE LINE CARRIES ALL BUT A HAIR OF WHAT CAKE WAS GIVEN.
		r.downMbit = 0.999 * applied()
		r.run(1)

		if r.controller.Down.Rate > applied() {
			t.Fatalf("the controller's rate %.2f ran ahead of what CAKE was given, %.2f", r.controller.Down.Rate,
				applied())
		}
	}

	if r.controller.Down.Limit < 440 {
		t.Errorf("five minutes of a line carrying every probe moved it from 400 to only %.1f",
			r.controller.Down.Limit)
	}
}
