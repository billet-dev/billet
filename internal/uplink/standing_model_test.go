package uplink

import (
	"math/rand/v2"
	"testing"
	"time"
)

// homeLine is a 100 Mbit/s line a home shares with the host, whose gateway queues: a
// round's traffic past the line adds to one queue everybody waits in, 200 ms deep at
// most, and what it does not use drains it. The host downloads demand, let through at
// CAKE's rate; the home downloads neighbour, and holds a queue of standing at least,
// as a sender that fills whatever is there does. path is what the way to the
// reflectors is longer by, past the provider's router. A model, not a measurement.
type homeLine struct {
	demand, neighbour func(n int) float64
	standing, path    func(n int) time.Duration
	rng               *rand.Rand
	queue             time.Duration
	window            []float64
	delays, router    Delays
}

func none(int) float64 { return 0 }

func still(int) time.Duration { return 0 }

// homeRun is what the home had: the queue its traffic waited in, over the rounds from
// tally on, the rounds over 15 ms, and what the host carried.
type homeRun struct {
	added           time.Duration
	over, cuts      int
	carried, rounds float64
	// stretch is the rounds in a row over 15 ms now, longest the most there were.
	stretch, longest int
}

func (r homeRun) mean() time.Duration { return r.added / time.Duration(max(1, r.rounds)) }

func (l *homeLine) drive(c *Controller, from, to, tally int) homeRun {
	const (
		ms       = time.Millisecond
		capacity = 100.0
	)

	var run homeRun

	for n := from; n < to; n++ {
		flowing := min(l.demand(n), c.Down.Rate)
		excess := (flowing + l.neighbour(n) - capacity) / capacity
		l.queue += time.Duration(excess * float64(Tick))
		l.queue = min(max(l.queue, l.standing(n)), 200*ms)

		noise := func() time.Duration { return time.Duration(l.rng.IntN(1500)) * time.Microsecond }
		o := Observation{}
		answered := map[string]time.Duration{}

		for i, r := range []string{"a", "b", "c"} {
			answered[r] = []time.Duration{7 * ms, 9 * ms, 12 * ms}[i] + noise() + l.queue + l.path(n)
		}

		l.window = lastRounds(append(l.window, flowing), int(rateWindow/Tick))
		seen := 0.0
		for _, f := range l.window {
			seen += f / float64(len(l.window))
		}

		o = probed(n, 1, seen, l.delays.Observe([]string{"a", "b", "c"}, answered))
		o.RouterAddr = "192.0.2.1"
		o.Router = l.router.Observe([]string{o.RouterAddr},
			map[string]time.Duration{o.RouterAddr: ms + noise() + l.queue})

		c.Step(o)
		l.delays.rebase(c.Rebase)

		if n < tally {
			continue
		}

		run.rounds++
		run.added += l.queue
		run.carried += flowing

		if l.queue > 15*ms {
			run.over++
			run.stretch++
			run.longest = max(run.longest, run.stretch)
		} else {
			run.stretch = 0
		}

		if c.Cause != CauseNone {
			run.cuts++
		}
	}

	return run
}

// proven is a run's controller with the download's line found at 84 Mbit/s and, with
// trust, a router seen to show this line's queue each way.
func proven(standing, trust bool) *Controller {
	p := DefaultParams()
	p.Standing = standing
	c := newRunController(1000, Options{Params: p, MaxDown: 100, MaxUp: 40})
	c.Down.Rate, c.Down.Limit = 0.9*84, 84

	if trust {
		c.proof = proof{Router: "192.0.2.1", Up: at(0), Down: at(0)}
	}

	return c
}

// burst is a host that wants all it can for on rounds of every period, and nothing
// for the rest.
func burst(on, period int) func(int) float64 {
	return func(n int) float64 {
		if n%period < on {
			return 1000
		}

		return 0.2
	}
}

// modelRuns is how many runs of the model each neighbour is judged over.
const modelRuns = 4

// THE HOME PAYS ALMOST NOTHING FOR IT, beside any of four neighbours and four ways a
// host may use the line, against the shaper that read every rise as this host's.
func TestANeighbourWaitsHardlyLongerForARiseBeingRead(t *testing.T) {
	t.Parallel()

	const ms = time.Millisecond

	stream := func(n int) float64 {
		if n > 20*minute && n < 140*minute {
			return 60
		}

		return 0
	}
	upload := func(n int) time.Duration {
		if n > 20*minute && n < 80*minute {
			return 40 * ms
		}

		return 0
	}
	bursty := func(n int) time.Duration {
		if n > 20*minute && n < 140*minute && n%(40*2) < 30*2 {
			return 40 * ms
		}

		return 0
	}

	// A SENDER THAT HOLDS A QUEUE USES THE LINE TOO: 60 of its 100 while it does.
	taking := func(standing func(int) time.Duration) func(int) float64 {
		return func(n int) float64 {
			if standing(n) > 0 {
				return 60
			}

			return 0
		}
	}

	for name, line := range map[string]homeLine{
		"a steady stream":             {neighbour: stream, standing: still},
		"a queue that stands":         {neighbour: taking(upload), standing: upload},
		"a queue, then a stream":      {neighbour: func(n int) float64 { return max(taking(upload)(n), stream(n-60*minute)) }, standing: upload},
		"a queue that comes and goes": {neighbour: taking(bursty), standing: bursty},
	} {
		for host, demand := range map[string]func(int) float64{
			"always": burst(1, 1), "a minute in five": burst(minute, 5*minute), "five seconds a minute": burst(10, minute),
			"twenty minutes in thirty": burst(20*minute, 30*minute),
		} {
			t.Run(name+", host "+host, func(t *testing.T) {
				t.Parallel()

				// HALF THE RUNS WITH THE ROUTER PROVED and half without.
				moved := false
				runs := map[bool]homeRun{}
				ends := map[bool]float64{}
				said := map[string]int{}

				// THE SAME NOISE UNDER BOTH RULES, over enough runs that where one probe
				// happened to fall does not decide.
				for seed := range uint64(modelRuns) {
					for _, standing := range []bool{false, true} {
						l := line
						l.demand, l.path, l.rng = demand, still, rand.New(rand.NewPCG(seed, 2))
						c := proven(standing, seed%2 == 0)
						c.Down.delay = account{Quiet: 7200}
						run, sum := l.drive(c, 0, 240*minute, 20*minute), runs[standing]
						sum.added += run.added
						sum.over += run.over
						sum.longest = max(sum.longest, run.longest)
						sum.cuts += run.cuts
						sum.carried += run.carried
						sum.rounds += run.rounds
						runs[standing] = sum
						ends[standing] += c.Down.Limit / modelRuns

						if standing {
							moved = moved || c.reading.what != ""
							said[c.reading.what+": "+c.reading.why]++
						}
					}
				}

				was, is := runs[false], runs[true]
				t.Logf("%s, host %s: home %v -> %v, over %d -> %d, longest %d -> %d, cuts %d -> %d, carried %.1f -> %.1f, line %.0f -> %.0f, %v",
					name, host, was.mean(), is.mean(), was.over, is.over, was.longest, is.longest, was.cuts, is.cuts,
					was.carried/was.rounds, is.carried/is.rounds, ends[false], ends[true], said)

				// A RULE THAT READ NOTHING would keep every bound.
				if !moved {
					t.Errorf("%s, host %s: no rise was read in any run", name, host)
				}

				// THE BOUNDS SET FOR A HOST THAT GETS ITS LINE BACK (#2470): two
				// percent more delay, half a minute more of the 220 over 15 ms, and no
				// stretch over it longer than there was.
				if is.mean() > was.mean()+was.mean()/50 {
					t.Errorf("%s, host %s: the home waited %v, over two percent more than %v", name, host, is.mean(), was.mean())
				}

				if more := time.Duration(is.over-was.over) * Tick / modelRuns; more > 30*time.Second {
					t.Errorf("%s, host %s: the home was over 15 ms for %v longer a run", name, host, more)
				}

				if is.longest > was.longest {
					t.Errorf("%s, host %s: the home's longest stretch over 15 ms was %d rounds, from %d", name, host, is.longest, was.longest)
				}
			})
		}
	}
}

// THE DAY BEHIND #2470, FROM ITS JOURNAL'S FIVE-MINUTE REPORTS AND CUTS (what fell
// between them is made up): a path that grew 16.5 ms under a host whose downloads were
// short bursts, the line found at 83.7 before it. No router had been proved, so the
// rise is unread and the line drifts back, where it had stood near 13 for two and a half
// hours.
func TestTheLineHeldLowOnALongerPathComesBack(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		trust  bool
		within int
	}{{false, 60 * minute}, {true, 5 * minute}} {
		ends := map[bool]float64{}

		for _, standing := range []bool{false, true} {
			// FIVE CUTS IN 68 SECONDS TOOK IT TO THE FLOOR, one a burst.
			l := homeLine{neighbour: none, standing: still, rng: rand.New(rand.NewPCG(1, 2)),
				demand: func(n int) float64 {
					switch {
					case n < 10*minute:
						return 0.2
					case n < 11*minute+8*2:
						return []float64{60, 45, 30, 20, 12, 11}[(n-10*minute)/26]
					case n%(2*minute) < 4:
						return 11
					}

					return 0.2
				},
				path: func(n int) time.Duration {
					if n >= 10*minute {
						return 16500 * time.Microsecond
					}

					return 0
				}}
			c := proven(standing, tc.trust)
			c.Down.Limit, c.Down.Rate = 83.7, 0.9*83.7
			l.drive(c, 0, 12*minute, 0)

			if low := c.Down.Limit; low > 60 {
				t.Fatalf("the cuts left the line at %.1f; this needs it cut well under the 83.7 it was", low)
			}

			l.drive(c, 12*minute, 12*minute+tc.within, 0)
			ends[standing] = c.Down.Limit
			t.Logf("trust %v, standing %v: the line at %.1f after %d minutes, %s: %s", tc.trust, standing, c.Down.Limit,
				tc.within/minute, c.reading.what, c.reading.why)
		}

		if ends[true] < 83.6 || ends[false] > 60 {
			t.Errorf("with a router trusted %v the line came back to %.1f, and to %.1f before", tc.trust, ends[true], ends[false])
		}
	}
}

// CUTS THAT WERE RIGHT STAY. The same line that afternoon, from its journal: another
// device's queue of about 94 ms for eight minutes, then this host downloading into it
// for three, eleven cuts to the floor, and a clear line after with the host moving 11 to
// 17. No line had been found and the host had been idle, so there is nothing to go back
// to and the line is what probes carried, exactly as before.
func TestCutsForARealQueueAreNotUndone(t *testing.T) {
	t.Parallel()

	limits := map[bool]float64{}

	for _, standing := range []bool{false, true} {
		l := homeLine{neighbour: none, path: still, rng: rand.New(rand.NewPCG(3, 4)),
			demand: func(n int) float64 {
				if n < 18*minute {
					return 0.2
				}

				return 17
			},
			standing: func(n int) time.Duration {
				switch {
				case n < 10*minute || n > 21*minute:
					return 0
				case n < 18*minute:
					return time.Duration(40+n%7*18) * time.Millisecond
				}

				return time.Duration(10+n%5*12) * time.Millisecond
			}}
		c := proven(standing, false)
		c.Down.Limit, c.Down.Rate = 0, 25
		l.drive(c, 0, 90*minute, 0)

		limits[standing] = c.Down.Limit
		t.Logf("standing %v: the line at %.1f, %s: %s", standing, c.Down.Limit, c.reading.what, c.reading.why)

		if c.Down.drift.To != 0 || c.reading.what == readPath {
			t.Errorf("a real queue's line drifts to %.1f, read as %q", c.Down.drift.To, c.reading.what)
		}
	}

	if limits[true] != limits[false] || limits[true] == 0 {
		t.Errorf("the line stands at %.1f, and at %.1f before", limits[true], limits[false])
	}
}
