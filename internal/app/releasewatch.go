package app

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/rollout"
)

const (
	// watchEvery is how often the waiting work is looked at, and watchStepsEvery the
	// newest rollout's steps, whose read covers a week of jobs.
	watchEvery      = 30 * time.Second
	watchStepsEvery = 5 * time.Minute
	// nothingStartsFor is how long a host starts none of the waiting work before it is said.
	nothingStartsFor = 5 * time.Minute
	// queueFresh is how old a tier's published queue may be and still speak for now.
	queueFresh = 2 * time.Minute
	// verdictFresh is how long after a verdict was reached a control plane that has just
	// started still says it.
	verdictFresh = 4 * time.Hour
)

// releaseWatch says in the log what the rule of #2611 would have done with the release
// a rollout installed. REPORT ONLY: it holds nothing, writes nothing, and nothing reads
// what it decides.
type releaseWatch struct {
	queues   func(ctx context.Context) ([]alloc.TierQueue, error)
	room     func(ctx context.Context, tier string) ([]alloc.MeasuredRoom, error)
	asked    func(ctx context.Context, tier string, failedSince time.Time) (map[string]int, error)
	launched func(ctx context.Context, tier string, since time.Time, open map[string]string) ([]string, error)
	// open is a tier's launches no host has answered, each lease with its host.
	open  func(tier string) map[string]string
	steps func(ctx context.Context) (*rollout.Rollout, []rollout.WatchStep, error)
	// holds is server.admission_order: hold, under which a host is kept for a tier that
	// waits and another tier that is refused it is not told so.
	holds   bool
	release string
	now     func() time.Time
	log     *slog.Logger

	// idle is each host that starts none of a tier's waiting work, and verdicts what was
	// last said of each step.
	idle      map[tierHost]*idleSpell
	verdicts  map[string]rollout.WatchVerdict
	nextSteps time.Time
}

// tierHost is one host and one tier it serves. JUDGED A HOST AT A TIME, because the
// others, still on the old release, go on launching beside the one that does not.
type tierHost struct{ tier, host string }

// idleSpell is one spell of a host starting nothing while it could.
type idleSpell struct {
	since time.Time
	// expected is how much of it the host was seen expected to launch, and seen when it was
	// last looked at. THE TIME BETWEEN IS NOT EVIDENCE: a look at each end of an hour that
	// said nothing would otherwise name a host for two instants.
	expected time.Duration
	seen     time.Time
	why      string
	said     bool
}

func newReleaseWatch(a *alloc.Allocator, open func(tier string) map[string]string, store *rollout.Store,
	order config.AdmissionOrder, release string, log *slog.Logger,
) *releaseWatch {
	return &releaseWatch{holds: order == config.AdmissionHold, queues: a.TierQueues, room: a.MeasuredRooms,
		asked: a.HostsAsked, launched: a.HostsLaunched, open: open, steps: store.Watch, release: release, now: time.Now,
		log: log, idle: map[tierHost]*idleSpell{},
		verdicts: map[string]rollout.WatchVerdict{}}
}

func (w *releaseWatch) run(ctx context.Context) {
	ticker := time.NewTicker(watchEvery)
	defer ticker.Stop()

	for {
		w.look(ctx)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *releaseWatch) look(ctx context.Context) {
	w.lookQueues(ctx)

	if now := w.now(); !now.Before(w.nextSteps) {
		w.nextSteps = now.Add(watchStepsEvery)
		w.lookSteps(ctx)
	}
}

// lookQueues is the second signal: a host was given jobs, or has room by its own measure
// for those GitHub has assigned, and launches none.
func (w *releaseWatch) lookQueues(ctx context.Context) {
	queues, err := w.queues(ctx)
	if err != nil {
		w.unread(ctx, "the tiers' queues", err)

		return
	}

	// A QUEUE NOBODY PUBLISHES ANY MORE waits for nothing, and would hide every host for good.
	waiting, now := 0, w.now()
	for i := range queues {
		if n := queues[i].Listener.Unstarted; (n == nil || *n > 0) && freshQueue(queues[i].ObservedAt, now) {
			waiting++
		}
	}

	for i := range queues {
		// A HOST MAY BE KEPT FOR ANOTHER TIER THAT WAITS, so its room is no evidence.
		kept := w.holds && waiting > 1

		if err := w.lookQueue(ctx, &queues[i], kept); err != nil {
			w.unread(ctx, "whether tier "+queues[i].Tier+"'s work is stuck", err)
		}
	}
}

// givenBackFor is how long a job a host gave back failed still says it was given one: a
// refused job is bought for again within a minute.
const givenBackFor = 2 * time.Minute

// Why a host is expected to launch, a closed set.
const (
	idleAsked  = "jobs were given to it"
	idleRoom   = "it has room by its own measure"
	idleUnread = "it has room by its charges, and gave no reading"
	idleGuard  = "it has room by its own measure, and its memory guard refuses it"
)

// lookQueue follows one tier's spells. What could not be read leaves them as they were: it
// neither begins one nor ends one.
func (w *releaseWatch) lookQueue(ctx context.Context, q *alloc.TierQueue, kept bool) error {
	now := w.now()

	// WHAT GITHUB HAS WAITING MAY BE UNKNOWN, and is while a tier's only launch hangs. The
	// jobs a host was given are in the ledger all the same.
	known := !q.Unreadable && q.Listener.Unstarted != nil && freshQueue(q.ObservedAt, now)
	waiting := "unknown"
	if known {
		waiting = strconv.Itoa(*q.Listener.Unstarted)
	}

	// WORK HELD BEHIND ANOTHER TIER IS THE ADMISSION ORDER'S DOING, and the tier it waits for
	// is looked at itself: room is no evidence then, of a host's fault or of its end.
	waits := known && *q.Listener.Unstarted > 0
	silent := waits && (kept || q.Listener.HeldBy != "")

	open := w.open(q.Tier)

	expected, err := w.expected(ctx, q, waits && !silent, open)
	if err != nil {
		return err
	}

	for key, spell := range w.idle {
		if key.tier != q.Tier {
			continue
		}

		launched, err := w.launched(ctx, q.Tier, spell.since, open)
		if err != nil {
			return err
		}

		_, still := expected[key.host]

		switch {
		case slices.Contains(launched, key.host):
			w.ended(key, "it carried out a launch")
		case still:
		case !known && spell.why != idleAsked:
		case silent && spell.why != idleAsked:
			spell.seen = now
		default:
			w.ended(key, "it is no longer expected to launch")
		}
	}

	for host, why := range expected {
		key := tierHost{q.Tier, host}

		spell := w.idle[key]
		if spell == nil {
			w.idle[key] = &idleSpell{since: now, seen: now, why: why}

			continue
		}

		// A LOOK OR TWO THAT COULD NOT BE READ is counted, and a longer silence is not.
		spell.expected += min(now.Sub(spell.seen), queueFresh)
		spell.seen, spell.why = now, why

		if spell.said || spell.expected < nothingStartsFor {
			continue
		}

		spell.said = true
		w.log.Warn("a host starts none of the work that waits; in a rollout this would hold the next host "+
			"(report only, #2611)", "tier", q.Tier, "node", host, "why", why, "since", spell.since,
			"waiting", waiting, "refusal", q.Listener.Refusal, "release", w.release)
	}

	return nil
}

// freshQueue says whether a queue published at at still speaks for now.
func freshQueue(at string, now time.Time) bool {
	published, err := time.Parse(time.RFC3339Nano, at)

	return err == nil && now.Sub(published) <= queueFresh
}

// expected is each host that should be launching a tier's work, and why, its room among the
// reasons only where byRoom.
func (w *releaseWatch) expected(ctx context.Context, q *alloc.TierQueue, byRoom bool, open map[string]string,
) (map[string]string, error) {
	out := map[string]string{}

	if byRoom {
		rooms, err := w.room(ctx, q.Tier)
		if err != nil {
			return nil, err
		}

		for _, room := range rooms {
			switch {
			case room.Unread:
				out[room.Host] = idleUnread
			case room.Refused:
				out[room.Host] = idleGuard
			default:
				out[room.Host] = idleRoom
			}
		}
	}

	asked, err := w.asked(ctx, q.Tier, w.now().Add(-givenBackFor))
	if err != nil {
		return nil, err
	}

	for host := range asked {
		out[host] = idleAsked
	}

	for _, host := range open {
		out[host] = idleAsked
	}

	return out, nil
}

// ended ends a host's spell, and says how long one that was said lasted.
func (w *releaseWatch) ended(key tierHost, why string) {
	if spell := w.idle[key]; spell.said {
		w.log.Info("a host that started nothing is over it (report only, #2611)", "tier", key.tier, "node", key.host,
			"why", why, "lasted", w.now().Sub(spell.since).Round(time.Second), "release", w.release)
	}

	delete(w.idle, key)
}

// lookSteps is the first signal: what the newest rollout's steps came to, each verdict
// said once.
func (w *releaseWatch) lookSteps(ctx context.Context) {
	r, steps, err := w.steps(ctx)
	if err != nil {
		w.unread(ctx, "the newest rollout's jobs", err)

		return
	}

	for i := range steps {
		s := &steps[i]
		key := r.ID + "/" + s.Host

		if w.verdicts[key] == s.Verdict || s.Verdict == rollout.WatchWaiting || s.Verdict == rollout.WatchUnknown {
			continue
		}

		w.verdicts[key] = s.Verdict

		if w.now().Sub(s.Until) > verdictFresh {
			continue
		}

		step := "the control plane"
		if s.Host != "" {
			step = s.Host
		}

		level := slog.LevelInfo
		if s.Verdict == rollout.WatchHolds {
			level = slog.LevelWarn
		}

		w.log.Log(ctx, level, "judged a step of the rollout (report only, #2611)", "rollout", r.ID,
			"release", r.TargetVersion, "step", step, "verdict", s.Verdict, "jobs", s.Jobs,
			"launches_failed", s.LaunchFailed, "before_registration", s.Unregistered, "jobs_lost", s.Lost, "usual_share", s.Usual,
			"usual_days", s.UsualDays, "from", s.From, "until", s.Until)
	}
}

func (w *releaseWatch) unread(ctx context.Context, what string, err error) {
	if ctx.Err() == nil {
		w.log.Warn("could not read "+what+"; the release watch looks again (report only, #2611)", "error", err)
	}
}
