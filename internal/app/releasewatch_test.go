package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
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
	// others is what a second tier has waiting, where it has a queue at all, and othersDead
	// that nobody publishes it any more.
	others     *int
	othersDead bool
	measured   []alloc.MeasuredRoom
	// given is the jobs each host holds and has not begun, and launching the hosts that
	// launch all the time.
	given     map[string]int
	launching map[string]bool
	// hung is the launches no host has answered.
	hung map[string]string
	// uncounted is a listener that cannot say what GitHub has waiting.
	uncounted bool
	err       error
	judged    []rollout.WatchStep
}

func newWatching() *watching {
	w := &watching{clock: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC), waiting: 2,
		measured: []alloc.MeasuredRoom{{Host: "epyc-1"}}}
	w.releaseWatch = &releaseWatch{
		queues: func(context.Context) ([]alloc.TierQueue, error) {
			at := w.clock
			if w.stale {
				at = at.Add(-queueFresh - time.Second)
			}

			queues := []alloc.TierQueue{{Tier: "linux", ObservedAt: at.Format(time.RFC3339Nano),
				Listener: alloc.ListenerCapacity{Unstarted: &w.waiting, HeldBy: w.heldBy}}}
			if w.uncounted {
				queues[0].Listener.Unstarted = nil
			}
			if w.others != nil {
				if w.othersDead {
					at = at.Add(-time.Hour)
				}

				queues = append(queues, alloc.TierQueue{Tier: "wide", ObservedAt: at.Format(time.RFC3339Nano),
					Listener: alloc.ListenerCapacity{Unstarted: w.others}})
			}

			return queues, nil
		},
		room:  func(context.Context, string) ([]alloc.MeasuredRoom, error) { return w.measured, w.err },
		asked: func(context.Context, string, time.Time) (map[string]int, error) { return w.given, nil },
		launched: func(context.Context, string, time.Time, map[string]string) ([]string, error) {
			return slices.Sorted(maps.Keys(w.launching)), nil
		},
		open: func(string) map[string]string { return w.hung },
		steps: func(context.Context) (*rollout.Rollout, []rollout.WatchStep, error) {
			return &rollout.Rollout{ID: "r1", TargetVersion: "v0.93.0"}, w.judged, nil
		},
		release: "v0.93.0", now: func() time.Time { return w.clock },
		log:  slog.New(slog.NewTextHandler(&w.log, nil)),
		idle: map[tierHost]*idleSpell{}, verdicts: map[string]rollout.WatchVerdict{},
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
		"an old count":            func(w *watching) { w.stale = true },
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

	// A HOST THAT GAVE NO READING is said apart, not taken for one without room.
	// So is one whose own guard refuses it.
	for says, room := range map[string]alloc.MeasuredRoom{
		"gave no reading":             {Host: "epyc-1", Unread: true},
		"its memory guard refuses it": {Host: "epyc-1", Refused: true},
	} {
		w := newWatching()
		w.measured = []alloc.MeasuredRoom{room}
		w.pass(t.Context(), 6*time.Minute)

		if !strings.Contains(w.log.String(), says) {
			t.Errorf("%+v is not said apart:\n%s", room, &w.log)
		}
	}
}

// ANOTHER HOST'S LAUNCHES DO NOT HIDE IT, nor does a queue GitHub counts empty because
// its jobs were given to the host that starts none.
func TestAHostThatStartsNothingIsSaidBesideOneThatDoes(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(*watching){
		"it has room":    func(*watching) {},
		"it holds a job": func(w *watching) { w.waiting, w.given = 0, map[string]int{"epyc-1": 1, "epyc-2": 1} },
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
	w.pass(t.Context(), 2*time.Minute)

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
		"a job it was given":  func(w *watching) { w.given = map[string]int{"epyc-1": 1} },
		"a launch that hangs": func(w *watching) { w.hung = map[string]string{"lease-1": "epyc-1"} },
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

			w.given, w.hung = nil, nil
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
	*w.others, w.given = 1, map[string]int{"epyc-1": 1}
	w.pass(t.Context(), 6*time.Minute)
	w.given = nil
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
	w.judged = []rollout.WatchStep{{Verdict: rollout.WatchGoesOn, Until: old},
		{Host: "epyc-1", Verdict: rollout.WatchWaiting, Until: w.clock}}
	w.pass(t.Context(), 20*time.Minute)

	if w.log.Len() != 0 {
		t.Fatalf("an old verdict or an open step was said:\n%s", &w.log)
	}

	w.judged[1].Verdict, w.judged[1].Until = rollout.WatchHolds, w.clock
	w.pass(t.Context(), 20*time.Minute)

	if got := w.log.String(); strings.Count(got, "judged a step") != 1 ||
		!strings.Contains(got, "level=WARN") || !strings.Contains(got, "step=epyc-1 verdict=holds") {
		t.Errorf("the hold was not said once as a warning:\n%s", got)
	}
}
