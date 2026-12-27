package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/rollout"
)

// watching is a release watch over facts a test sets, its log and its clock.
type watching struct {
	*releaseWatch
	log     bytes.Buffer
	clock   time.Time
	waiting int
	heldBy  string
	stale   bool
	// polled is that GitHub last answered long ago, under a count republished since, and
	// borrowed what another tier's runners cover of it.
	polled   bool
	borrowed int
	// others is what a second tier has waiting, where it has a queue at all, and othersDead
	// that nobody publishes it any more.
	others     *int
	othersDead bool
	// othersCovered is that another tier's runners serve all it has waiting.
	othersCovered bool
	measured      []alloc.MeasuredRoom
	// answers is how each host answers its launches, and launching the hosts that carry one
	// out all the time.
	answers   map[string]nodeplane.HostLaunches
	launching map[string]bool
	// uncounted is a listener that cannot say what GitHub has waiting.
	uncounted bool
	err       error
	queuesErr error
	// full is that the tier has as many launches under way as it may, and counted that GitHub
	// gave its count now.
	full, counted bool
	// outdated is that work GitHub delivered since changed what the count says.
	outdated bool
	rollout  string
	steps    []rollout.WatchStep
	stepsErr error
	// skipped is how many steps the last look did not ask about again.
	skipped int
}

func newWatching() *watching {
	w := &watching{rollout: "r1", clock: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC), waiting: 2,
		measured: []alloc.MeasuredRoom{{Host: "epyc-1"}}}
	w.releaseWatch = &releaseWatch{
		queues: func(context.Context) ([]alloc.TierQueue, error) {
			if w.queuesErr != nil {
				return nil, w.queuesErr
			}

			at := w.clock
			if w.stale {
				at = at.Add(-queueFresh - time.Second)
			}

			answered := at
			if w.polled {
				answered = at.Add(-queueFresh - time.Second)
			}

			queues := []alloc.TierQueue{{Tier: "linux", ObservedAt: at.Format(time.RFC3339Nano),
				Listener: alloc.ListenerCapacity{Unstarted: &w.waiting, Borrowed: w.borrowed, HeldBy: w.heldBy,
					AnsweredAt: answered.Format(time.RFC3339Nano), CountedAt: at.Add(-time.Hour).Format(time.RFC3339Nano)}}}
			queues[0].Listener.LaunchesFull = w.full
			if w.counted {
				queues[0].Listener.CountedAt = at.Format(time.RFC3339Nano)
			}
			if w.outdated {
				queues[0].Listener.CountedAt = ""
			}
			if w.uncounted {
				queues[0].Listener.Unstarted = nil
			}
			if w.others != nil {
				if w.othersDead {
					at = at.Add(-time.Hour)
				}

				covered := 0
				if w.othersCovered {
					covered = *w.others
				}

				queues = append(queues, alloc.TierQueue{Tier: "wide", ObservedAt: at.Format(time.RFC3339Nano),
					Listener: alloc.ListenerCapacity{Unstarted: w.others, Borrowed: covered,
						AnsweredAt: at.Format(time.RFC3339Nano), CountedAt: at.Format(time.RFC3339Nano)}})
			}

			return queues, nil
		},
		room: func(context.Context, string) ([]alloc.MeasuredRoom, error) { return w.measured, w.err },
		launches: func(tier string) map[string]nodeplane.HostLaunches {
			out := map[string]nodeplane.HostLaunches{}
			if tier != "linux" {
				return out
			}

			for host, l := range w.answers {
				out[host] = l
			}
			for host := range w.launching {
				l := out[host]
				l.Carried = w.clock
				out[host] = l
			}

			return out
		},
		steps: func(_ context.Context, decided func(id, host string) bool) (*rollout.Rollout, []rollout.WatchStep, error) {
			w.skipped = 0
			for i := range w.steps {
				if decided(w.rollout, w.steps[i].Host) {
					w.skipped++
				}
			}

			return &rollout.Rollout{ID: w.rollout, TargetVersion: "v0.93.0"}, w.steps, w.stepsErr
		},
		release: "v0.93.0", now: func() time.Time { return w.clock },
		log:  slog.New(slog.NewTextHandler(&w.log, nil)),
		idle: map[tierHost]*idleSpell{}, decided: map[string]bool{},
	}

	return w
}

// pass looks every half minute for d.
func (w *watching) pass(ctx context.Context, d time.Duration) {
	for end := w.clock.Add(d); w.clock.Before(end); w.clock = w.clock.Add(watchEvery) {
		w.look(ctx)
	}
	w.look(ctx)
}

// sent is a launch each host has been sent and has not answered.
func sent(hosts ...string) map[string]nodeplane.HostLaunches {
	out := map[string]nodeplane.HostLaunches{}
	for _, host := range hosts {
		out[host] = nodeplane.HostLaunches{Open: 1}
	}

	return out
}

const (
	stuckSaid   = "a host starts none of the work that waits"
	unstuckSaid = "a host that started nothing is over it"
)

// WORK THAT WAITS BESIDE A HOST WITH ROOM is said once after five minutes, and once more
// when it ends.
func TestWorkThatWaitsWhileNothingStartsIsSaid(t *testing.T) {
	t.Parallel()

	w := newWatching()
	w.pass(t.Context(), nothingStartsFor-watchEvery)

	if w.log.Len() != 0 {
		t.Fatalf("it spoke before five minutes:\n%s", &w.log)
	}

	w.pass(t.Context(), 10*time.Minute)

	if n := strings.Count(w.log.String(), stuckSaid); n != 1 || !strings.Contains(w.log.String(), "epyc-1") {
		t.Fatalf("it was said %d times, want once naming the host:\n%s", n, &w.log)
	}

	w.launching = map[string]bool{"epyc-1": true}
	w.look(t.Context())

	if !strings.Contains(w.log.String(), unstuckSaid) {
		t.Errorf("its end was not said:\n%s", &w.log)
	}
}

func TestWorkThatWaitsForAReasonIsNotSaid(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(*watching){
		"nothing waits":         func(w *watching) { w.waiting = 0 },
		"held for another tier": func(w *watching) { w.heldBy = "big" },
		"no host has room":      func(w *watching) { w.measured = nil },
		"launches go on":        func(w *watching) { w.launching = map[string]bool{"epyc-1": true} },
		"a host may be kept for another tier": func(w *watching) {
			w.holds, w.others = true, new(int)
			*w.others = 1
		},
		"an old count":                    func(w *watching) { w.stale = true },
		"an old count published again":    func(w *watching) { w.polled = true },
		"another tier's runners cover it": func(w *watching) { w.borrowed = w.waiting },
		"its launches are all under way":  func(w *watching) { w.full = true },
		"it gave no reading": func(w *watching) {
			w.measured = []alloc.MeasuredRoom{{Host: "epyc-1", Unread: true}}
		},
		"a room it could not ask": func(w *watching) { w.err = errors.New("no answer") },
	} {
		w := newWatching()
		set(w)
		w.pass(t.Context(), 20*time.Minute)

		if strings.Contains(w.log.String(), stuckSaid) {
			t.Errorf("%s: it was said:\n%s", name, &w.log)
		}
	}

	// NO HOST IS KEPT where nothing else waits, or under another admission order.
	for name, set := range map[string]func(w *watching, others *int){
		"nothing else waits": func(w *watching, others *int) { w.holds, w.others = true, others },
		"another order":      func(w *watching, others *int) { *others, w.others = 1, others },
	} {
		w := newWatching()
		set(w, new(int))
		w.pass(t.Context(), 6*time.Minute)

		if !strings.Contains(w.log.String(), stuckSaid) {
			t.Errorf("%s: it was not said:\n%s", name, &w.log)
		}
	}

	// A HOST ITS OWN GUARD REFUSES is said apart.
	w := newWatching()
	w.measured = []alloc.MeasuredRoom{{Host: "epyc-1", Refused: true}}
	w.pass(t.Context(), 6*time.Minute)

	if !strings.Contains(w.log.String(), "its memory guard refuses it") {
		t.Errorf("it is not said apart:\n%s", &w.log)
	}
}

// ANOTHER HOST'S LAUNCHES DO NOT HIDE IT, nor does a queue GitHub counts empty because
// its jobs were given to the host that starts none.
func TestAHostThatStartsNothingIsSaidBesideOneThatDoes(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(*watching){
		"it has room":    func(*watching) {},
		"it holds a job": func(w *watching) { w.waiting, w.answers = 0, sent("epyc-1", "epyc-2") },
	} {
		w := newWatching()
		w.launching = map[string]bool{"epyc-2": true}
		set(w)
		w.pass(t.Context(), 20*time.Minute)

		if got := w.log.String(); strings.Count(got, stuckSaid) != 1 || !strings.Contains(got, "node=epyc-1") {
			t.Errorf("%s: want epyc-1 alone said, once:\n%s", name, got)
		}
	}
}

// AN ANSWER THAT DID NOT COME ENDS NOTHING: the spell goes on from where it began.
func TestAnUnreadLookNeitherBeginsNorEndsASpell(t *testing.T) {
	t.Parallel()

	w := newWatching()
	w.pass(t.Context(), 3*time.Minute)
	w.stale = true
	w.pass(t.Context(), time.Minute)
	w.stale = false
	w.pass(t.Context(), 2*time.Minute-watchEvery)

	// WHAT IT COULD NOT READ IS NOT COUNTED either.
	if w.log.Len() != 0 {
		t.Errorf("the minute it could not read was counted:\n%s", &w.log)
	}

	w.pass(t.Context(), 2*watchEvery)

	if !strings.Contains(w.log.String(), stuckSaid) {
		t.Errorf("a minute it could not read began the count again:\n%s", &w.log)
	}
}

// A HOST THAT HOLDS A JOB IS SAID WHOEVER CAN COUNT THE QUEUE: while a tier's only launch
// hung, its listener said nothing of what waits, and the host was never named (a frozen
// Docker, 2026-12-25). Room alone says nothing then.
func TestAHostThatHoldsAJobIsSaidWithoutTheQueue(t *testing.T) {
	t.Parallel()

	blind := map[string]func(w *watching){
		"no count":     func(w *watching) { w.uncounted = true },
		"an old count": func(w *watching) { w.stale = true },
	}
	holds := map[string]func(w *watching){
		"a launch that hangs": func(w *watching) { w.answers = sent("epyc-1") },
		"a launch it never answered": func(w *watching) {
			w.answers = map[string]nodeplane.HostLaunches{"epyc-1": {Carried: w.clock.Add(-time.Hour), Silent: w.clock}}
		},
	}

	for how, blinded := range blind {
		for what, hold := range holds {
			w := newWatching()
			blinded(w)
			w.pass(t.Context(), 10*time.Minute)

			if w.log.Len() != 0 {
				t.Errorf("%s: room alone was said:\n%s", how, &w.log)
			}

			hold(w)
			w.pass(t.Context(), 6*time.Minute)

			if !strings.Contains(w.log.String(), stuckSaid) || !strings.Contains(w.log.String(), "waiting=unknown") {
				t.Errorf("%s, %s: it was not said:\n%s", how, what, &w.log)
			}

			w.answers = nil
			w.look(t.Context())

			if !strings.Contains(w.log.String(), unstuckSaid) {
				t.Errorf("%s, %s: its end was not said:\n%s", how, what, &w.log)
			}
		}
	}
}

// A SECOND TIER THAT WAITS NOW AND THEN DOES NOT HIDE IT: under hold, room is no evidence
// while it does, and that ends no spell.
func TestAnotherTiersWaitEndsNoSpell(t *testing.T) {
	t.Parallel()

	w := newWatching()
	w.holds, w.others = true, new(int)

	for range 4 {
		*w.others = 0
		w.pass(t.Context(), 2*time.Minute)
		*w.others = 1
		w.look(t.Context())
	}

	*w.others = 0
	w.look(t.Context())

	if !strings.Contains(w.log.String(), stuckSaid) {
		t.Errorf("it was hidden:\n%s", &w.log)
	}

	// BUT A JOB IT NO LONGER HOLDS is over, whoever waits.
	w = newWatching()
	w.waiting, w.holds, w.others = 1, true, new(int)
	*w.others, w.answers = 1, sent("epyc-1")
	w.pass(t.Context(), 6*time.Minute)
	w.answers = nil
	w.look(t.Context())

	if !strings.Contains(w.log.String(), unstuckSaid) {
		t.Errorf("its end was not said:\n%s", &w.log)
	}
}

// THE TIME NOTHING WAS SEEN IN IS NOT COUNTED: a moment of room before another tier's long
// wait and one after it are two instants, in either admission order.
func TestTimeThatSaidNothingIsNotCounted(t *testing.T) {
	t.Parallel()

	for name, silence := range map[string]func(w *watching, on bool){
		"kept for another tier": func(w *watching, on bool) {
			w.holds, w.others = true, new(int)
			if on {
				*w.others = 1
			}
		},
		"held behind another tier": func(w *watching, on bool) {
			w.heldBy = ""
			if on {
				w.heldBy = "wide"
			}
		},
		"no answer for a while": func(w *watching, on bool) { w.stale = on },
	} {
		w := newWatching()
		w.look(t.Context())

		// SHORT ONES BETWEEN SINGLE LOOKS add up to nothing either.
		for range 4 {
			if name == "no answer for a while" {
				break
			}

			silence(w, true)
			w.pass(t.Context(), 2*time.Minute)
			silence(w, false)
			w.look(t.Context())
		}

		silence(w, true)
		w.pass(t.Context(), 20*time.Minute)
		silence(w, false)
		w.look(t.Context())

		if w.log.Len() != 0 {
			t.Errorf("%s: two looks named a host:\n%s", name, &w.log)
		}

		// AND IT GOES ON FROM THERE.
		w.pass(t.Context(), 6*time.Minute)

		if !strings.Contains(w.log.String(), stuckSaid) {
			t.Errorf("%s: it was never said:\n%s", name, &w.log)
		}
	}
}

// A SPELL ENDS WHILE ANOTHER TIER WAITS where the host launches or nothing of its own
// tier waits, and a tier whose listener is gone keeps no host out of sight.
func TestASpellEndsWhileAnotherTierWaits(t *testing.T) {
	t.Parallel()

	for name, end := range map[string]func(w *watching){
		"it launched":       func(w *watching) { w.launching = map[string]bool{"epyc-1": true} },
		"its work was done": func(w *watching) { w.waiting = 0 },
	} {
		w := newWatching()
		w.holds, w.others = true, new(int)
		w.pass(t.Context(), 6*time.Minute)
		*w.others = 1
		w.look(t.Context())

		if strings.Contains(w.log.String(), unstuckSaid) {
			t.Fatalf("%s: it ended before:\n%s", name, &w.log)
		}

		end(w)
		w.look(t.Context())

		if !strings.Contains(w.log.String(), unstuckSaid) {
			t.Errorf("%s: its end was not said:\n%s", name, &w.log)
		}
	}

	w := newWatching()
	w.holds, w.others, w.othersDead = true, new(int), true
	*w.others = 1
	w.pass(t.Context(), 6*time.Minute)

	if !strings.Contains(w.log.String(), stuckSaid) {
		t.Errorf("a queue nobody publishes hid it:\n%s", &w.log)
	}
}

// EACH VERDICT IS SAID ONCE, and one reached long ago not at all.
func TestAStepsVerdictIsSaidOnce(t *testing.T) {
	t.Parallel()

	w := newWatching()
	w.waiting = 0
	old := w.clock.Add(-verdictFresh - time.Minute)
	w.steps = []rollout.WatchStep{{Verdict: rollout.WatchGoesOn, Until: old},
		{Host: "epyc-1", Verdict: rollout.WatchWaiting, Until: w.clock}}
	w.pass(t.Context(), 20*time.Minute)

	if w.log.Len() != 0 {
		t.Fatalf("an old verdict or an open step was said:\n%s", &w.log)
	}

	w.steps[1].Verdict, w.steps[1].Until = rollout.WatchHolds, w.clock
	w.pass(t.Context(), 20*time.Minute)

	if got := w.log.String(); strings.Count(got, "judged a step") != 1 ||
		!strings.Contains(got, "level=WARN") || !strings.Contains(got, "step=epyc-1 verdict=holds") {
		t.Errorf("the hold was not said once as a warning:\n%s", got)
	}

	// A STEP DECIDED IS NOT READ AGAIN, until another rollout has the same hosts.
	if w.skipped != 2 {
		t.Errorf("%d decided steps were skipped, want 2", w.skipped)
	}

	w.rollout = "r2"
	w.steps[1].Until = w.clock
	w.pass(t.Context(), 20*time.Minute)

	if got := w.log.String(); strings.Count(got, "judged a step") != 2 || !strings.Contains(got, "rollout=r2") {
		t.Errorf("the next rollout's hold was not said:\n%s", got)
	}
}

// HOW LONG AN ANSWER SPEAKS FOR: a refusal two minutes, and a launch never answered half an
// hour, unless the host has carried one out since.
func TestAnOldAnswerSaysNothing(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		ago  time.Duration
		at   func(at time.Time) nodeplane.HostLaunches
		want bool
	}{
		"refused now":     {0, func(at time.Time) nodeplane.HostLaunches { return nodeplane.HostLaunches{Refused: at} }, true},
		"refused before":  {givenBackFor + time.Second, func(at time.Time) nodeplane.HostLaunches { return nodeplane.HostLaunches{Refused: at} }, false},
		"silent":          {20 * time.Minute, func(at time.Time) nodeplane.HostLaunches { return nodeplane.HostLaunches{Silent: at} }, true},
		"silent long ago": {silentFor + time.Second, func(at time.Time) nodeplane.HostLaunches { return nodeplane.HostLaunches{Silent: at} }, false},
		"silent, then not": {time.Minute, func(at time.Time) nodeplane.HostLaunches {
			return nodeplane.HostLaunches{Silent: at, Carried: at.Add(time.Second), Heard: at.Add(time.Second)}
		}, false},
		"silent, then refused": {givenBackFor + time.Minute, func(at time.Time) nodeplane.HostLaunches {
			return nodeplane.HostLaunches{Silent: at, Refused: at.Add(time.Second), Heard: at.Add(time.Second)}
		}, false},
		"silent, then draining": {time.Minute, func(at time.Time) nodeplane.HostLaunches {
			return nodeplane.HostLaunches{Silent: at, Heard: at.Add(time.Second)}
		}, false},
		"nothing was ever sent": {0, func(time.Time) nodeplane.HostLaunches { return nodeplane.HostLaunches{} }, false},
	} {
		w := newWatching()

		got, _, err := w.expected(t.Context(), &alloc.TierQueue{Tier: "linux"}, false,
			map[string]nodeplane.HostLaunches{"epyc-1": tc.at(w.clock.Add(-tc.ago))})
		if err != nil || (got["epyc-1"] == idleAsked) != tc.want {
			t.Errorf("%s: expected %v, %v, want it named = %v", name, got, err, tc.want)
		}
	}
}

// A HOST THAT WAS SENT WORK IS NAMED though its tier's room cannot be read.
func TestARoomThatCannotBeReadHidesNoLaunch(t *testing.T) {
	t.Parallel()

	w := newWatching()
	w.err, w.answers = errors.New("no answer"), sent("epyc-1")
	w.pass(t.Context(), 6*time.Minute)

	if !strings.Contains(w.log.String(), stuckSaid) {
		t.Errorf("it was hidden:\n%s", &w.log)
	}
}

// A TIER ANOTHER'S RUNNERS SERVE WAITS FOR NO HOST, so none is kept for it.
func TestACoveredTierKeepsNoHost(t *testing.T) {
	t.Parallel()

	w := newWatching()
	w.holds, w.others, w.othersCovered = true, new(int), true
	*w.others = 1
	w.pass(t.Context(), 6*time.Minute)

	if !strings.Contains(w.log.String(), stuckSaid) {
		t.Errorf("a tier that waits for nothing hid it:\n%s", &w.log)
	}
}

// A LOOK THAT SAID NOTHING BETWEEN TWO THAT DID breaks the row, however close they were.
func TestOnlyLooksInARowAreCounted(t *testing.T) {
	t.Parallel()

	w := newWatching()

	// A LATE LOOK, ONE THAT READS NOTHING, AND ONE ON TIME are 58 seconds apart at most.
	for range 30 {
		w.look(t.Context())
		w.clock = w.clock.Add(29 * time.Second)
		w.stale = true
		w.look(t.Context())
		w.stale = false
		w.clock = w.clock.Add(29 * time.Second)
	}

	if w.log.Len() != 0 {
		t.Errorf("looks that were not in a row named a host:\n%s", &w.log)
	}
}

// WHAT WAS JUDGED IS SAID though another step could not be read.
func TestAVerdictIsSaidBesideAnUnreadStep(t *testing.T) {
	t.Parallel()

	w := newWatching()
	w.waiting, w.stepsErr = 0, errors.New("no answer")
	w.steps = []rollout.WatchStep{{Verdict: rollout.WatchUnknown},
		{Host: "epyc-1", Verdict: rollout.WatchHolds, Until: w.clock}}
	w.look(t.Context())

	if got := w.log.String(); !strings.Contains(got, "step=epyc-1 verdict=holds") || !strings.Contains(got, "could not read") {
		t.Errorf("want the verdict and what could not be read:\n%s", got)
	}
}

// A TIER THAT IS ALWAYS BUSY gets no empty answer, and its count is as new as the message
// that brought it.
func TestABusyTiersCountSpeaksForNow(t *testing.T) {
	t.Parallel()

	w := newWatching()
	w.polled, w.counted = true, true
	w.pass(t.Context(), 6*time.Minute)

	if !strings.Contains(w.log.String(), stuckSaid) {
		t.Errorf("a count GitHub had just given said nothing:\n%s", &w.log)
	}
}

// A HOST THAT WAS SENT WORK IS NAMED though no tier's queue can be read, and no other is.
func TestQueuesThatCannotBeReadHideNoLaunch(t *testing.T) {
	t.Parallel()

	for name, sentTo := range map[string][]string{"sent": {"epyc-1"}, "sent nothing": nil} {
		w := newWatching()
		w.waiting = 0
		w.look(t.Context())

		w.waiting, w.queuesErr, w.answers = 2, errors.New("no answer"), sent(sentTo...)
		w.pass(t.Context(), 6*time.Minute)

		if got := strings.Contains(w.log.String(), stuckSaid); got != (sentTo != nil) {
			t.Errorf("%s: it was said = %v:\n%s", name, got, &w.log)
		}
	}
}

// THE NEWEST ROLLOUT IS ASKED FOR WITHIN ONE READ'S TIME, and its steps within the look's.
func TestTheNewestRolloutIsReadWithinItsBound(t *testing.T) {
	t.Parallel()

	within := func(ctx context.Context) time.Duration {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("a read has no bound")
		}

		return time.Until(deadline)
	}

	look := newestSteps(func(ctx context.Context, _ int) ([]rollout.Rollout, error) {
		if left := within(ctx); left > lookReadWithin {
			t.Errorf("the newest rollout is read for up to %s, want %s", left, lookReadWithin)
		}

		return []rollout.Rollout{{ID: "r1"}}, nil
	}, func(ctx context.Context, r *rollout.Rollout, _ func(string) bool) ([]rollout.WatchStep, error) {
		if left := within(ctx); left <= lookReadWithin || r.ID != "r1" {
			t.Errorf("%s's steps are given %s, want the look's own time", r.ID, left)
		}

		return []rollout.WatchStep{{}}, nil
	})

	ctx, cancel := context.WithTimeout(t.Context(), lookStepsWithin)
	defer cancel()

	if _, steps, err := look(ctx, func(string, string) bool { return false }); err != nil || len(steps) != 1 {
		t.Errorf("the look answered %v, %v", steps, err)
	}
}

// A COUNT FROM BEFORE WORK THAT CHANGED IT names no host, however lately GitHub answered.
func TestAnOutdatedCountNamesNoHost(t *testing.T) {
	t.Parallel()

	w := newWatching()
	w.outdated = true
	w.pass(t.Context(), 6*time.Minute)

	if w.log.Len() != 0 {
		t.Errorf("a count nothing vouches for named a host:\n%s", &w.log)
	}
}

// A CONTROL PLANE THAT HAS READ NO QUEUE YET asks its configured tiers' launches.
func TestAWatchBeginsWithTheConfiguredTiers(t *testing.T) {
	t.Parallel()

	built := newReleaseWatch(nil, nil, nil, []config.Tier{{Label: "linux"}, {Label: "mac"}}, config.AdmissionFair,
		"v0.93.0", slog.New(slog.DiscardHandler))
	if !slices.Equal(built.tiers, []string{"linux", "mac"}) {
		t.Fatalf("it begins with %v", built.tiers)
	}

	w := newWatching()
	w.tiers, w.queuesErr, w.answers = built.tiers, errors.New("no answer"), sent("epyc-1")
	w.pass(t.Context(), 6*time.Minute)

	if !strings.Contains(w.log.String(), stuckSaid) {
		t.Errorf("queues never read hid a launch:\n%s", &w.log)
	}
}
