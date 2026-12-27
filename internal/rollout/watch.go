package rollout

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
	"github.com/billet-dev/billet/internal/version"
)

// The rule a release is watched by after each step of its rollout (#2611). FIXED, WITH NO
// SETTING, until a real fault says otherwise: replayed over 45 days of one deployment it
// held none of 50 releases. REPORT ONLY: nothing waits on a verdict yet.
const (
	// watchSettle is how long after a step counting begins, so a restart's own trouble is
	// not the release's.
	watchSettle = 5 * time.Minute
	// watchLeast and watchMost bound how long a step is watched.
	watchLeast = 30 * time.Minute
	watchMost  = 4 * time.Hour
	// watchJobs is how many jobs are enough, and watchMacJobs on a Mac.
	watchJobs    = 50
	watchMacJobs = 20
	// watchFailures, watchShare and watchTimes are what is worse: this many failures, this
	// share of jobs, and this many times the usual share, all three.
	watchFailures = 5
	watchShare    = 0.02
	watchTimes    = 5
	// watchUsualDays is how many days the usual share is the median of, and
	// watchUsualJobs the fewest jobs a day counts with.
	watchUsualDays = 7
	watchUsualJobs = 20
)

// WatchVerdict is what the rule would have done after a step.
type WatchVerdict string

// The verdicts, a closed set.
const (
	// WatchWaiting is a step without enough jobs yet and time left.
	WatchWaiting WatchVerdict = "waiting"
	// WatchGoesOn is a step that would have passed.
	WatchGoesOn WatchVerdict = "goes_on"
	// WatchTooFew is a step that would have gone on with too few jobs to compare.
	WatchTooFew WatchVerdict = "too_few_jobs"
	// WatchHolds is a step that would have held the rollout.
	WatchHolds WatchVerdict = "holds"
	// WatchUnknown is a step whose beginning the ledger does not say.
	WatchUnknown WatchVerdict = "unknown"
)

// WatchStep is one step of a rollout and what its jobs came to.
type WatchStep struct {
	// Host is the host that moved, "" for the control plane, judged by every job.
	Host string
	// From is when counting began, zero where the ledger does not say, and Until the
	// moment the verdict was reached, or the last looked at.
	From, Until time.Time
	// Jobs started, or failed to launch before one did, which LaunchFailed counts. Lost
	// are jobs that started and billet then lost.
	Jobs, LaunchFailed, Lost int
	// Unregistered is how many of LaunchFailed ended before GitHub registered a runner,
	// which GitHub not answering does as well as a bad release.
	Unregistered int
	// Need is how many jobs are enough.
	Need int
	// Usual is the usual share of failures, and UsualDays how many days it is taken from;
	// zero days is nothing to compare with.
	Usual     float64
	UsualDays int
	Verdict   WatchVerdict
	// provider is the host's own backend, "" for the control plane and a host whose
	// registration is gone, which are compared with every job.
	provider string
}

// watchReadWithin bounds each read the report makes, and each is a transaction of its own:
// a ledger may have one connection for every read of the control plane's, so this is how
// long the report may keep it from what places a job. watchReadOf is how much of the jobs
// one read covers.
const (
	watchReadWithin = time.Second
	watchReadOf     = time.Hour
)

// Watcher judges the steps of a rollout, and of whichever one follows it. IT KEEPS WHAT IS
// USUAL, which ended where the rollout began and is read once, and where it stopped, so a
// look that ran out of time goes on from there in the next. For one goroutine.
type Watcher struct {
	s       *Store
	rollout string
	usual   [watchUsualDays]usualDay
	// read is how many hours of each of those days have been.
	read [watchUsualDays]int
	next int
}

// NewWatcher begins a watch.
func (s *Store) NewWatcher() *Watcher { return &Watcher{s: s} }

// Watch judges a rollout's steps by what the ledger holds of its jobs, or answers no steps
// where nothing has moved. It changes nothing. A step decided names is not judged again and
// is answered WatchUnknown; decided may be nil. WITH AN ERROR IT STILL ANSWERS THE STEPS IT
// JUDGED, the others WatchUnknown.
func (w *Watcher) Watch(ctx context.Context, r *Rollout, decided func(host string) bool) ([]WatchStep, error) {
	now := w.s.now().UTC()

	began, err := time.Parse(time.RFC3339Nano, r.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("rollout: read when %s began: %w", r.ID, err)
	}

	if w.rollout != r.ID {
		*w = Watcher{s: w.s, rollout: r.ID}
	}

	var steps []WatchStep

	if err := w.s.watchRead(ctx, func(ctx context.Context, q state.ReadOps) error {
		var err error

		steps, err = watchSteps(ctx, q, r, began)

		return err
	}); err != nil {
		return nil, err
	}

	hours := map[time.Time]map[string][]outcome{}

	for i := range steps {
		at := (w.next + i) % len(steps)

		step := &steps[at]
		if step.From.IsZero() || (decided != nil && decided(step.Host)) {
			continue
		}

		if err := w.judge(ctx, step, hours, began, now); err != nil {
			// THE NEXT LOOK BEGINS PAST IT, so one that is never read hides no other.
			w.next = at + 1

			return steps, err
		}
	}

	w.next = 0

	return steps, nil
}

// judge reads what one step is judged by, and judges it. hours are the reads this look has
// made, by host and all of them under "", which steps close together share.
func (w *Watcher) judge(ctx context.Context, step *WatchStep, hours map[time.Time]map[string][]outcome,
	began, now time.Time,
) error {
	// ASKED HERE TOO, since a step whose hours were all read asks nothing else.
	if err := ctx.Err(); err != nil {
		return err
	}

	// THE USUAL SHARE ENDS WHERE THE ROLLOUT BEGAN, so what the release does is never part of
	// what it is compared with.
	// AN HOUR AT A TIME, each kept, or a day too busy for one read would never be read.
	for day := range w.usual {
		for ; w.read[day] < int(24*time.Hour/watchReadOf); w.read[day]++ {
			until := began.Add(-time.Duration(day)*24*time.Hour - time.Duration(w.read[day])*watchReadOf)

			before, err := w.s.outcomes(ctx, until.Add(-watchReadOf), until)
			if err != nil {
				return err
			}

			w.usual[day] = w.usual[day].and(usualOf(before, began))
		}
	}

	end := step.From.Add(watchMost)

	var since []outcome

	judgeStep(step, nil, step.From)

	// JUDGED AS EACH HOUR IS READ, since a job is known no sooner than it was queued: an hour
	// that cannot be read hides nothing decided before it.
	for at := step.From.Truncate(watchReadOf); at.Before(end) && at.Before(now); at = at.Add(watchReadOf) {
		until := at.Add(watchReadOf)

		read, ok := hours[at]
		if !ok {
			all, err := w.s.outcomes(ctx, at, until)
			if err != nil {
				*step = WatchStep{Host: step.Host, From: step.From, Verdict: WatchUnknown, provider: step.provider}

				return err
			}

			read = map[string][]outcome{"": all}
			for _, o := range all {
				if o.node != "" {
					read[o.node] = append(read[o.node], o)
				}
			}

			hours[at] = read
		}

		// EACH STEP HAS ITS OWN JOBS, those queued once it had settled.
		for _, o := range read[step.Host] {
			if !o.queued.Before(step.From) && o.queued.Before(end) {
				since = append(since, o)
			}
		}

		slices.SortStableFunc(since, func(a, b outcome) int { return a.at.Compare(b.at) })

		// ITS OWN JOBS SAY WHAT IT RAN, before a registration that may be gone or another
		// machine's of the same name.
		if step.Host != "" {
			if i := slices.IndexFunc(since, func(o outcome) bool { return o.provider != "" }); i >= 0 {
				step.provider = since[i].provider
			}
		}

		step.Usual, step.UsualDays = usualShare(&w.usual, step.provider)

		if until.After(now) {
			until = now
		}

		judgeStep(step, since, until)

		if step.Verdict != WatchWaiting {
			return nil
		}
	}

	return nil
}

// watchRead is one bounded read of the report's.
func (s *Store) watchRead(ctx context.Context, read func(context.Context, state.ReadOps) error) error {
	ctx, cancel := context.WithTimeout(ctx, watchReadWithin)
	defer cancel()

	return s.db.View(ctx, func(tx state.Querier) error { return read(ctx, state.ReadQueries(tx)) })
}

// countedFrom is when a step that moved at at begins to count: a whole minute, since what
// became of a job is read by the minute.
func countedFrom(at time.Time) time.Time {
	return at.Add(watchSettle + time.Minute - 1).Truncate(time.Minute)
}

// watchSteps is what has moved, the control plane first and each host in the order it did.
func watchSteps(ctx context.Context, q state.ReadOps, r *Rollout, began time.Time) ([]WatchStep, error) {
	var steps []WatchStep

	if r.ControllerPhase.Converged() {
		step := WatchStep{Verdict: WatchUnknown}

		// WHEN THIS RELEASE FIRST SERVED THE LEDGER. The mark is the newest release's
		// alone, so a rollout a later release followed has none. ONE FROM BEFORE THE ROLLOUT is
		// not this step's: the version is a name, and other bytes of it may have served then.
		mark, err := q.ReadReleaseWatermark(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("rollout: read when the control plane moved: %w", err)
		}

		if at, perr := time.Parse(time.RFC3339Nano, mark.RecordedAt); err == nil && perr == nil &&
			version.Same(mark.Release, r.TargetVersion) && !at.Before(began) {
			step.From = countedFrom(at)
		}

		steps = append(steps, step)
	}

	nodes, err := q.ListRolloutNodeSteps(ctx, r.ID)
	if err != nil {
		return nil, fmt.Errorf("rollout: read the hosts of %s: %w", r.ID, err)
	}

	hosts := make([]WatchStep, 0, len(nodes))

	for i := range nodes {
		if !Phase(nodes[i].Phase).Converged() {
			continue
		}

		step := WatchStep{Host: nodes[i].Node, Verdict: WatchUnknown, provider: nodes[i].Provider}
		if at, err := time.Parse(time.RFC3339Nano, nodes[i].UpdatedAt); err == nil {
			step.From = countedFrom(at)
		}

		hosts = append(hosts, step)
	}

	slices.SortStableFunc(hosts, func(a, b WatchStep) int { return a.From.Compare(b.From) })

	return append(steps, hosts...), nil
}

// outcome is what became of some jobs in one minute.
type outcome struct {
	node, provider        string
	queued, at            time.Time
	started, failed, lost int
	// unregistered is how many of failed no runner was registered for.
	unregistered int
}

// watchStamp is a moment as the allocator writes a job's times. FIXED WIDTH, unlike ts:
// they are compared as text, and one with its zeros trimmed sorts after its own second.
func watchStamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z07:00") }

// outcomes is what became of the jobs queued from since until until, by the minutes they
// were queued in and it was known in.
func (s *Store) outcomes(ctx context.Context, since, until time.Time) ([]outcome, error) {
	var rows []ledgerdb.ListJobOutcomesByMinuteRow

	if err := s.watchRead(ctx, func(ctx context.Context, q state.ReadOps) error {
		var err error

		rows, err = q.ListJobOutcomesByMinute(ctx, ledgerdb.ListJobOutcomesByMinuteParams{
			Since: watchStamp(since), Until: watchStamp(until)})

		return err
	}); err != nil {
		return nil, fmt.Errorf("rollout: read what became of the jobs: %w", err)
	}

	out := make([]outcome, 0, len(rows))

	for i := range rows {
		queued, qerr := time.Parse("2006-01-02T15:04", rows[i].QueuedMinute)
		at, err := time.Parse("2006-01-02T15:04", rows[i].AtMinute)

		if err := errors.Join(qerr, err); err != nil {
			return nil, fmt.Errorf("rollout: read when a job was queued and its outcome known: %w", err)
		}

		out = append(out, outcome{node: rows[i].Node, provider: rows[i].Provider, queued: queued, at: at,
			started: int(rows[i].Started), failed: int(rows[i].LaunchFailed),
			unregistered: int(rows[i].Unregistered), lost: int(rows[i].Lost)})
	}

	return out, nil
}

// judgeStep walks a step's jobs minute by minute and stops where the rule would have
// decided. since are its jobs' outcomes in the order they were known.
func judgeStep(step *WatchStep, since []outcome, now time.Time) {
	step.Need = watchJobs
	if step.provider == "tart" {
		step.Need = watchMacJobs
	}

	step.Verdict, step.Until = WatchWaiting, time.Time{}
	step.Jobs, step.LaunchFailed, step.Unregistered, step.Lost = 0, 0, 0, 0
	end := step.From.Add(watchMost)

	for at := step.From; at.Before(end); at = at.Add(time.Minute) {
		// A MINUTE STILL RUNNING is read in the next look, whole.
		until := at.Add(time.Minute)
		if until.After(now) {
			return
		}

		step.Until = until

		for len(since) > 0 && !since[0].at.After(at) {
			step.Jobs += since[0].started + since[0].failed
			step.LaunchFailed += since[0].failed
			step.Unregistered += since[0].unregistered
			step.Lost += since[0].lost
			since = since[1:]
		}

		if step.worse() {
			step.Verdict = WatchHolds

			return
		}

		if step.Jobs >= step.Need && until.Sub(step.From) >= watchLeast {
			step.Verdict = WatchGoesOn

			return
		}
	}

	step.Verdict = WatchTooFew
	if step.LaunchFailed+step.Lost > 0 {
		step.Verdict = WatchHolds
	}
}

// worse is the rule: all three, never one alone.
func (s *WatchStep) worse() bool {
	failures := s.LaunchFailed + s.Lost

	return failures >= watchFailures &&
		float64(failures) >= math.Max(watchShare, watchTimes*s.Usual)*float64(s.Jobs)
}

// usualDay is one day's jobs and failures by provider.
type usualDay map[string]struct{ jobs, failures int }

// and is a day with more of it read.
func (d usualDay) and(more usualDay) usualDay {
	if d == nil {
		return more
	}

	for provider, n := range more {
		day := d[provider]
		day.jobs += n.jobs
		day.failures += n.failures
		d[provider] = day
	}

	return d
}

// usualOf counts a day's outcomes, those known before the rollout began. THE MINUTE IT BEGAN
// IN IS LEFT OUT, since an outcome's minute does not say which side of the moment it was.
func usualOf(before []outcome, began time.Time) usualDay {
	out := usualDay{}

	for i := range before {
		if o := &before[i]; !o.at.Add(time.Minute).After(began) {
			day := out[o.provider]
			day.jobs += o.started + o.failed
			day.failures += o.failed + o.lost
			out[o.provider] = day
		}
	}

	return out
}

// usualShare is the median share of failures of the days before the rollout, of one
// provider's jobs or of all, and how many days had enough of them. A HOST IS COMPARED WITH
// ITS KIND: a Mac's usual share is not a Linux host's.
func usualShare(days *[watchUsualDays]usualDay, provider string) (float64, int) {
	var shares []float64

	for _, day := range days {
		jobs, failures := 0, 0

		for of, n := range day {
			if provider == "" || of == provider {
				jobs += n.jobs
				failures += n.failures
			}
		}

		if jobs >= watchUsualJobs {
			shares = append(shares, float64(failures)/float64(jobs))
		}
	}

	if len(shares) == 0 {
		return 0, 0
	}

	slices.Sort(shares)
	mid := len(shares) / 2

	if len(shares)%2 == 0 {
		return (shares[mid-1] + shares[mid]) / 2, len(shares)
	}

	return shares[mid], len(shares)
}
