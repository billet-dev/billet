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
// a ledger may have one connection for every read of the control plane's, and the report
// must not keep it from what places a job.
const watchReadWithin = 5 * time.Second

// Watch judges a rollout's steps by what the ledger holds of its jobs, or answers no steps
// where nothing has moved. It changes nothing. A step decided names is not judged again and
// is answered WatchUnknown; decided may be nil.
func (s *Store) Watch(ctx context.Context, r *Rollout, decided func(host string) bool) ([]WatchStep, error) {
	now := s.now().UTC()

	began, err := time.Parse(time.RFC3339Nano, r.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("rollout: read when %s began: %w", r.ID, err)
	}

	var steps []WatchStep

	if err := s.watchRead(ctx, func(ctx context.Context, q state.ReadOps) error {
		var err error

		steps, err = watchSteps(ctx, q, r, began)

		return err
	}); err != nil {
		return nil, err
	}

	var (
		before []outcome
		usual  bool
	)

	for i := range steps {
		step := &steps[i]
		if step.From.IsZero() || (decided != nil && decided(step.Host)) {
			continue
		}

		// THE USUAL SHARE ENDS WHERE THE ROLLOUT BEGAN, so what the release does is never
		// part of what it is compared with.
		if !usual {
			if before, err = s.outcomes(ctx, began.Add(-watchUsualDays*24*time.Hour), began); err != nil {
				return nil, err
			}

			usual = true
		}

		// EACH STEP READS ITS OWN JOBS, those queued once it had settled.
		since, err := s.outcomes(ctx, step.From, step.From.Add(watchMost))
		if err != nil {
			return nil, err
		}

		judgeStep(step, since, before, began, now)
	}

	return steps, nil
}

// watchRead is one bounded read of the report's.
func (s *Store) watchRead(ctx context.Context, read func(context.Context, state.ReadOps) error) error {
	ctx, cancel := context.WithTimeout(ctx, watchReadWithin)
	defer cancel()

	return s.db.View(ctx, func(tx state.Querier) error { return read(ctx, state.ReadQueries(tx)) })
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
			step.From = at.Add(watchSettle)
		}

		steps = append(steps, step)
	}

	nodes, err := q.ListRolloutNodes(ctx, r.ID)
	if err != nil {
		return nil, fmt.Errorf("rollout: read the hosts of %s: %w", r.ID, err)
	}

	hosts := make([]WatchStep, 0, len(nodes))

	for i := range nodes {
		if !Phase(nodes[i].Phase).Converged() {
			continue
		}

		provider, err := q.ReadNodeProvider(ctx, nodes[i].Node)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("rollout: read what %s runs: %w", nodes[i].Node, err)
		}

		step := WatchStep{Host: nodes[i].Node, Verdict: WatchUnknown, provider: provider}
		if at, err := time.Parse(time.RFC3339Nano, nodes[i].UpdatedAt); err == nil {
			step.From = at.Add(watchSettle)
		}

		hosts = append(hosts, step)
	}

	slices.SortStableFunc(hosts, func(a, b WatchStep) int { return a.From.Compare(b.From) })

	return append(steps, hosts...), nil
}

// outcome is what became of some jobs in one minute.
type outcome struct {
	node, provider        string
	at                    time.Time
	started, failed, lost int
	// unregistered is how many of failed no runner was registered for.
	unregistered int
}

// watchStamp is a moment as the allocator writes a job's times. FIXED WIDTH, unlike ts:
// they are compared as text, and one with its zeros trimmed sorts after its own second.
func watchStamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z07:00") }

// outcomes is what became of the jobs queued from since until until, by minute.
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
		at, err := time.Parse("2006-01-02T15:04", rows[i].AtMinute)
		if err != nil {
			return nil, fmt.Errorf("rollout: read when a job's outcome was known: %w", err)
		}

		out = append(out, outcome{node: rows[i].Node, provider: rows[i].Provider, at: at,
			started: int(rows[i].Started), failed: int(rows[i].LaunchFailed),
			unregistered: int(rows[i].Unregistered), lost: int(rows[i].Lost)})
	}

	return out, nil
}

// judgeStep walks a step's jobs minute by minute and stops where the rule would have
// decided. since are its jobs' outcomes in order, and before those of the days that ended
// where the rollout began.
func judgeStep(step *WatchStep, since, before []outcome, began, now time.Time) {
	step.Need = watchJobs
	if step.provider == "tart" {
		step.Need = watchMacJobs
	}

	// A HOST IS COMPARED WITH ITS KIND: a Mac's usual share is not a Linux host's.
	step.Usual, step.UsualDays = usualShare(before, step.provider, began)

	step.Verdict = WatchWaiting
	end := step.From.Add(watchMost)

	for at := step.From.Truncate(time.Minute); at.Before(end); at = at.Add(time.Minute) {
		// A MINUTE STILL RUNNING is read in the next look, whole.
		until := at.Add(time.Minute)
		if until.After(now) {
			return
		}

		step.Until = until

		for len(since) > 0 && !since[0].at.After(at) {
			if o := since[0]; step.Host == "" || o.node == step.Host {
				step.Jobs += o.started + o.failed
				step.LaunchFailed += o.failed
				step.Unregistered += o.unregistered
				step.Lost += o.lost
			}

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

// usualShare is the median share of failures over the days that ended at began, of one
// provider's jobs or of all, and how many days had enough of them.
func usualShare(before []outcome, provider string, began time.Time) (float64, int) {
	var jobs, failures [watchUsualDays]int

	for i := range before {
		o := &before[i]

		day := int(began.Sub(o.at) / (24 * time.Hour))
		if !o.at.Before(began) || day >= watchUsualDays || (provider != "" && o.provider != provider) {
			continue
		}

		jobs[day] += o.started + o.failed
		failures[day] += o.failed + o.lost
	}

	var shares []float64

	for day := range jobs {
		if jobs[day] >= watchUsualJobs {
			shares = append(shares, float64(failures[day])/float64(jobs[day]))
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
