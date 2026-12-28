package app

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeplane"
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
	// lookWithin and lookStepsWithin bound a look, so one the ledger is slow to answer ends
	// rather than keep its connection from what places jobs.
	lookWithin      = 10 * time.Second
	lookStepsWithin = 30 * time.Second
	// lookReadWithin bounds one of its reads, which a ledger may have one connection for.
	lookReadWithin = time.Second
)

// releaseWatch says in the log what the rule of #2611 would have done with the release
// a rollout installed. REPORT ONLY: it holds nothing, writes nothing, and nothing reads
// what it decides.
type releaseWatch struct {
	queues func(ctx context.Context) ([]alloc.TierQueue, error)
	room   func(ctx context.Context, tier string) ([]alloc.MeasuredRoom, error)
	// launches is how each host answered this control plane's launches of a tier.
	launches func(tier string) map[string]nodeplane.HostLaunches
	steps    func(ctx context.Context, decided func(id, host string) bool) (*rollout.Rollout, []rollout.WatchStep, error)
	// holds is server.admission_order: hold, under which a host is kept for a tier that
	// waits and another tier that is refused it is not told so.
	holds bool
	// release is this control plane's own, never a host's, which may still be on another.
	release string
	now     func() time.Time
	log     *slog.Logger
	// tiers are those of the last look that could read them, and the configured ones before it.
	tiers []string
	// looks counts the looks at the queues, so two in a row are known from two apart.
	looks int

	// idle is each host that starts none of a tier's waiting work, and decided the steps of
	// judged, the newest rollout, whose verdict is reached.
	idle      map[tierHost]*idleSpell
	judged    string
	decided   map[string]bool
	nextSteps time.Time
}

// tierHost is one host and one tier it serves. JUDGED A HOST AT A TIME, because the
// others, still on the old release, go on launching beside the one that does not.
type tierHost struct{ tier, host string }

// idleSpell is one spell of a host starting nothing while it could.
type idleSpell struct {
	since time.Time
	// expected is how much of it lay between two looks in a row that both expected the host
	// to launch, and seen when the last such look was. NO OTHER TIME IS EVIDENCE: a look at
	// each end of an hour that said nothing would otherwise name a host for two instants.
	expected time.Duration
	seen     time.Time
	look     int
	why      string
	said     bool
}

func newReleaseWatch(a *alloc.Allocator, launches func(tier string) map[string]nodeplane.HostLaunches,
	store *rollout.Store, tiers []config.Tier, order config.AdmissionOrder, release string, log *slog.Logger,
) *releaseWatch {
	labels := make([]string, 0, len(tiers))
	for i := range tiers {
		labels = append(labels, tiers[i].Label)
	}

	return &releaseWatch{tiers: labels, holds: order == config.AdmissionHold, queues: a.TierQueues, room: a.MeasuredRooms,
		launches: launches, steps: newestSteps(store.History, store.NewWatcher().Watch), release: release, now: time.Now, log: log,
		idle: map[tierHost]*idleSpell{}, decided: map[string]bool{}}
}

// newestSteps judges the newest rollout's steps but those decided names, or answers no
// rollout where there has been none.
func newestSteps(history func(context.Context, int) ([]rollout.Rollout, error),
	watch func(context.Context, *rollout.Rollout, func(host string) bool) ([]rollout.WatchStep, error),
) func(context.Context, func(id, host string) bool) (*rollout.Rollout, []rollout.WatchStep, error) {
	return func(ctx context.Context, decided func(id, host string) bool) (*rollout.Rollout, []rollout.WatchStep, error) {
		// BOUNDED LIKE EVERY OTHER READ, since it may hold the one connection there is.
		read, cancel := context.WithTimeout(ctx, lookReadWithin)
		newest, err := history(read, 1)
		cancel()

		if err != nil || len(newest) == 0 {
			return nil, nil, err
		}

		r := &newest[0]
		steps, err := watch(ctx, r, func(host string) bool { return decided(r.ID, host) })

		return r, steps, err
	}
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
	queues, cancel := context.WithTimeout(ctx, lookWithin)
	w.lookQueues(queues)
	cancel()

	if now := w.now(); !now.Before(w.nextSteps) {
		w.nextSteps = now.Add(watchStepsEvery)

		steps, cancel := context.WithTimeout(ctx, lookStepsWithin)
		w.lookSteps(steps)
		cancel()
	}
}

// lookQueues is the second signal: a host was given jobs, or has room by its own measure
// for those GitHub has assigned, and launches none.
func (w *releaseWatch) lookQueues(ctx context.Context) {
	w.looks++

	read, cancel := context.WithTimeout(ctx, lookReadWithin)
	queues, err := w.queues(read)
	cancel()

	if err != nil {
		w.unread(ctx, "the tiers' queues", err)

		// WHAT A HOST WAS SENT IS KNOWN WITHOUT THE LEDGER, and what waits is not.
		queues = nil
		for _, tier := range w.tiers {
			queues = append(queues, alloc.TierQueue{Tier: tier, Unreadable: true})
		}
	} else {
		w.tiers = w.tiers[:0]
		for i := range queues {
			w.tiers = append(w.tiers, queues[i].Tier)
		}
	}

	// A QUEUE NOBODY PUBLISHES ANY MORE waits for nothing, and would hide every host for good.
	waiting, now := 0, w.now()
	for i := range queues {
		// ONE THAT CANNOT SAY WHAT WAITS may be the one a host is kept for.
		if due, known := dueOf(&queues[i], now); due > 0 || (!known && freshQueue(queues[i].ObservedAt, now)) {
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

// silentFor is how long a launch whose time passed without an answer says its host may
// still be frozen, unless it has answered one since.
const silentFor = 30 * time.Minute

// Why a host is expected to launch, a closed set.
const (
	idleAsked = "jobs were given to it"
	idleRoom  = "it has room by its own measure"
	idleGuard = "it has room by its own measure, and its memory guard refuses it"
)

// lookQueue follows one tier's spells. What could not be read leaves them as they were: it
// neither begins one nor ends one.
func (w *releaseWatch) lookQueue(ctx context.Context, q *alloc.TierQueue, kept bool) error {
	now := w.now()

	// WHAT GITHUB HAS WAITING MAY BE UNKNOWN, and is while a tier's only launch hangs. What a
	// host was sent is known all the same.
	due, known := dueOf(q, now)

	waiting := "unknown"
	if known {
		waiting = strconv.Itoa(due)
	}

	// WORK HELD BEHIND ANOTHER TIER IS THE ADMISSION ORDER'S DOING, and the tier it waits for
	// is looked at itself: room is no evidence then, of a host's fault or of its end.
	// NOR IS IT WHILE THE TIER HAS AS MANY LAUNCHES UNDER WAY AS IT MAY: a slow one on another
	// host leaves this one unasked.
	silent := due > 0 && (kept || q.Listener.HeldBy != "" || q.Listener.LaunchesFull)

	launches := w.launches(q.Tier)

	// ROOM THAT COULD NOT BE READ is no evidence, and hides nothing a host was sent.
	expected, unread, err := w.expected(ctx, q, due > 0 && !silent, launches)
	silent = silent || err != nil

	for key, spell := range w.idle {
		if key.tier != q.Tier {
			continue
		}

		_, still := expected[key.host]

		switch {
		case launches[key.host].Carried.After(spell.since):
			w.ended(key, "it carried out a launch")
			delete(expected, key.host)
		case still, unread[key.host]:
		case (!known || silent) && spell.why != idleAsked:
		default:
			w.ended(key, "it is no longer expected to launch")
		}
	}

	for host, why := range expected {
		key := tierHost{q.Tier, host}

		spell := w.idle[key]
		if spell == nil {
			w.idle[key] = &idleSpell{since: now, seen: now, look: w.looks, why: why}

			continue
		}

		// A LOOK BETWEEN THAT COULD NOT BE READ breaks the row.
		if gap := now.Sub(spell.seen); spell.look == w.looks-1 && gap < 2*watchEvery {
			spell.expected += gap
		}

		spell.seen, spell.look, spell.why = now, w.looks, why

		if spell.said || spell.expected < nothingStartsFor {
			continue
		}

		spell.said = true
		w.log.Warn("a host starts none of the work that waits; in a rollout this would hold the next host "+
			"(report only, #2611)", "tier", q.Tier, "node", host, "why", why, "since", spell.since,
			"waiting", waiting, "refusal", q.Listener.Refusal, "control_plane_release", w.release)
	}

	return err
}

// dueOf is how much of a tier's work waits for a runner of its own, less what another tier's
// runners cover, and whether that is known. A listener publishes its last count again and
// again, so the count is dated by when GitHub gave it, or last answered that nothing was new.
// ONE WITH NO DATE OF ITS OWN is from before work that changed it, and no empty answer since
// vouches for it.
func dueOf(q *alloc.TierQueue, now time.Time) (int, bool) {
	if q.Unreadable || q.Listener.Unstarted == nil || q.Listener.CountedAt == "" ||
		!freshQueue(q.ObservedAt, now) ||
		(!freshQueue(q.Listener.AnsweredAt, now) && !freshQueue(q.Listener.CountedAt, now)) {
		return 0, false
	}

	return max(*q.Listener.Unstarted-q.Listener.Borrowed, 0), true
}

// freshQueue says whether a queue published at at still speaks for now.
func freshQueue(at string, now time.Time) bool {
	published, err := time.Parse(time.RFC3339Nano, at)

	return err == nil && now.Sub(published) <= queueFresh
}

// expected is each host that should be launching a tier's work, and why, its room among the
// reasons only where byRoom. unread are those whose room is not known, a guarded host that
// gave no reading: no evidence for them, or against. With an error, what the hosts were sent
// is answered all the same.
func (w *releaseWatch) expected(ctx context.Context, q *alloc.TierQueue, byRoom bool,
	launches map[string]nodeplane.HostLaunches,
) (map[string]string, map[string]bool, error) {
	var (
		out, unread = map[string]string{}, map[string]bool{}
		failed      error
	)

	if byRoom {
		read, cancel := context.WithTimeout(ctx, lookReadWithin)
		rooms, err := w.room(read, q.Tier)
		cancel()

		if err != nil {
			rooms, failed = nil, err
		}

		for _, room := range rooms {
			switch {
			case room.Unread:
				unread[room.Host] = true
			case room.Refused:
				out[room.Host] = idleGuard
			default:
				out[room.Host] = idleRoom
			}
		}
	}

	now := w.now()

	for host, l := range launches {
		if l.Open > 0 || lately(l.Refused, now, givenBackFor) ||
			(lately(l.Silent, now, silentFor) && l.Silent.After(l.Heard)) {
			out[host] = idleAsked
		}
	}

	return out, unread, failed
}

// lately says whether at is a moment no longer ago than d.
func lately(at, now time.Time, d time.Duration) bool { return !at.IsZero() && now.Sub(at) <= d }

// ended ends a host's spell, and says how long one that was said lasted.
func (w *releaseWatch) ended(key tierHost, why string) {
	if spell := w.idle[key]; spell.said {
		w.log.Info("a host that started nothing is over it (report only, #2611)", "tier", key.tier, "node", key.host,
			"why", why, "lasted", w.now().Sub(spell.since).Round(time.Second), "control_plane_release", w.release)
	}

	delete(w.idle, key)
}

// lookSteps is the first signal: what the newest rollout's steps came to, each verdict
// said once.
func (w *releaseWatch) lookSteps(ctx context.Context) {
	r, steps, err := w.steps(ctx, func(id, host string) bool { return id == w.judged && w.decided[host] })
	if err != nil {
		w.unread(ctx, "the newest rollout's jobs", err)
	}

	if r != nil && r.ID != w.judged {
		w.judged = r.ID
		clear(w.decided)
	}

	for i := range steps {
		s := &steps[i]

		if w.decided[s.Host] || s.Verdict == rollout.WatchWaiting || s.Verdict == rollout.WatchUnknown {
			continue
		}

		w.decided[s.Host] = true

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
	// A LOOK THAT RAN OUT OF TIME is said, and a control plane that stops is not.
	if !errors.Is(ctx.Err(), context.Canceled) {
		w.log.Warn("could not read "+what+"; the release watch looks again (report only, #2611)", "error", err)
	}
}
