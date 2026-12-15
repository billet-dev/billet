package api

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/webauth"
)

// The statistics' windows, by the word a request names one with, and the one a request
// that names none is over.
var statsWindows = map[string]time.Duration{"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour}

const defaultStatsWindow = "7d"

// The statistics' bounds: how long one read of a window is shared by every caller, how
// many requests one person makes a minute, how many workflows the answer names, and how
// long one read may take.
const (
	statsShared      = time.Minute
	statsKept        = 5 * time.Minute
	statsPerMinute   = 30
	statsComputing   = 4
	slowestWorkflows = 10
	statsReadBudget  = 30 * time.Second
	// beforeGrace is how long a request that compares waits for the window before once its own
	// window is read: the read carries on for whoever asks next, and this answer says it was
	// not in time.
	beforeGrace = 5 * time.Second
)

// histogramEdges are where a tier's histograms divide its waits and runs: below the first is
// the first bucket, a wait below zero among it, and from the last on is the last.
var histogramEdges = []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second, time.Minute,
	2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour}

var statsParameters = []Parameter{
	{Name: "window", Description: "the jobs that started in the last 24h, 7d or 30d; default 7d"},
	{Name: "repository", Description: "only this repository, owner/name, compared without case"},
	{Name: "tier", Description: "only this tier"},
	{Name: "compare", Description: "before: the same figures over the window just before this one, where they compare"},
}

// JobStats is how long the jobs the caller may see waited and ran, tier by tier, and the
// workflows that ran longest, over the jobs that started in a window. Every figure is over
// the jobs the caller may see and nothing else; a job that started in the window but
// whose wait or run is not recorded is counted in Jobs and left out of that figure.
type JobStats struct {
	// Window is the window asked for, and Since and Until its ends, RFC 3339 in UTC: the
	// moment the read it was answered from was made, which every caller shares for a
	// minute.
	Window string `json:"window"`
	Since  string `json:"since"`
	Until  string `json:"until"`
	// Partial says the jobs you may see in the window are more than one read takes, so their oldest are left
	// out of every figure.
	Partial bool        `json:"partial"`
	Tiers   []TierStats `json:"tiers"`
	// SlowestWorkflows are the workflows whose runs took longest at p90, at most ten, the
	// slowest first.
	SlowestWorkflows []WorkflowStats `json:"slowest_workflows"`
	// HistogramEdgesMillis are where every tier's histograms divide: a histogram has one
	// bucket more than its edges, the first below the first edge, the last from the last on.
	HistogramEdgesMillis []int64 `json:"histogram_edges_ms"`
	// Before is the window just before this one, null unless the request asked to compare.
	Before *StatsBefore `json:"before"`
}

// StatsBeforeState is what became of a comparison with the window before.
type StatsBeforeState string

// The states of a comparison with the window before, a closed set.
const (
	// BeforeCompared: both windows are whole, and the ledger was recording jobs before the
	// window before began; Tiers holds its figures.
	BeforeCompared StatsBeforeState = "compared"
	// BeforePartial: the jobs the caller may see in this window or the one before are more than one read takes, so one
	// lost its oldest and a change between them would be the bound's.
	BeforePartial StatsBeforeState = "partial"
	// BeforeUnrecorded: the ledger records no job that started before the window before
	// began, so it may not have been recording then, and its few jobs or none say nothing.
	BeforeUnrecorded StatsBeforeState = "unrecorded"
	// BeforeUnreadable: the window before could not be read.
	BeforeUnreadable StatsBeforeState = "unreadable"
	// BeforeNotInTime: the window before was not read in time for this answer; it is still
	// being read, and a request a moment later is likely to have it.
	BeforeNotInTime StatsBeforeState = "not_in_time"
)

// StatsBefore is the window just before a statistics answer's, over the same jobs the caller
// may see and asked for. Since and Until are its own ends, empty where it was not read (this
// window partial, the one before unreadable or not in time): it is read apart, within a minute
// of the window it is before. Tiers are its tiers' figures, as the answer's, given only when
// State is compared. The state is the deployment's, as Partial is: whether it recorded any job
// before the window before began, or held more than one read takes in either window, says
// nothing of any one repository.
type StatsBefore struct {
	// State is compared, partial, unrecorded, unreadable or not_in_time.
	State StatsBeforeState `json:"state"`
	Since string           `json:"since"`
	Until string           `json:"until"`
	Tiers []TierStats      `json:"tiers"`
}

// TierStats is one tier's figures.
type TierStats struct {
	Tier string `json:"tier"`
	Jobs int    `json:"jobs"`
	// Wait is from GitHub queueing a job to its start, over the jobs with both recorded;
	// GitHub's clock and billet's meet there, so a wait can be a little below zero.
	Wait Percentiles `json:"wait"`
	// Run is from a job's start to GitHub's result reaching billet.
	Run Percentiles `json:"run"`
	// VCPUHours is the vCPUs each job's lease was charged times how long it ran, over the
	// VCPUJobs jobs whose run and charge are both recorded: null for none, never zero.
	VCPUHours *float64 `json:"vcpu_hours"`
	VCPUJobs  int      `json:"vcpu_jobs"`
	// CPUUsed is the CPU its jobs used over the CPU their leases were charged for, across
	// the CPUMeasured jobs whose host measured CPU, each over the window its host measured:
	// null when none was measured, never zero. The job's VMM's own threads count, so it
	// can pass 1.
	CPUUsed     *float64 `json:"cpu_used"`
	CPUMeasured int      `json:"cpu_measured"`
	// WaitHistogram and RunHistogram count the jobs of Wait and Run by the answer's
	// histogram edges: each sums to that measure's count.
	WaitHistogram []int `json:"wait_histogram"`
	RunHistogram  []int `json:"run_histogram"`
}

// WorkflowStats is one workflow's runs, owner/name/path on every ref.
type WorkflowStats struct {
	Workflow string      `json:"workflow"`
	Jobs     int         `json:"jobs"`
	Run      Percentiles `json:"run"`
}

// Percentiles is one distribution, nearest rank, each with the job that holds it, so a
// figure leads to a job: Count is how many jobs it is over, and each percentile is null
// for none.
type Percentiles struct {
	Count     int    `json:"count"`
	P50Millis *int64 `json:"p50_ms"`
	P50Lease  string `json:"p50_lease"`
	P90Millis *int64 `json:"p90_ms"`
	P90Lease  string `json:"p90_lease"`
	P99Millis *int64 `json:"p99_ms"`
	P99Lease  string `json:"p99_lease"`
}

// statsRead is one read of the statistics' window: every job that started in it, every
// repository's.
type statsRead = windowRead[[]alloc.JobFact]

// sharedStats is the statistics' shared read: a window is up to 200,000 rows, and any
// signed-in browser may ask for one.
type sharedStats = sharedRead[[]alloc.JobFact]

func newSharedStats(now func() time.Time) *sharedStats {
	return newSharedRead[[]alloc.JobFact](now, statsShared, statsKept, statsPerMinute, statsComputing,
		statsReadBudget)
}

// beforeFacts is one read of the window before: its jobs, and the earliest start the ledger
// records, read together.
type beforeFacts struct {
	facts    []alloc.JobFact
	earliest time.Time
	recorded bool
}

// sharedBefore is the read of the window before each window. Its people and its places are
// unused: a request is counted and computes under the statistics' own.
type sharedBefore = sharedRead[beforeFacts]

func newSharedBefore(now func() time.Time) *sharedBefore {
	return newSharedRead[beforeFacts](now, statsShared, statsKept, statsPerMinute, statsComputing,
		statsReadBudget)
}

// beforeAnswer is what a request that compares got of the window before.
type beforeAnswer struct {
	read windowRead[beforeFacts]
	err  error
}

var (
	refuseStatsTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"too many requests for statistics just now; try again in a minute"}
	refuseStatsUnreadable = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the jobs could not be read; try again"}
)

// statsQuery is a statistics request, read and checked.
type statsQuery struct {
	window, repository, tier string
	span                     time.Duration
	compare                  bool
	// split is what the trends are split by, tier or workflow; the trends' alone.
	split string
}

// readStatsQuery reads a statistics request. A parameter given at all and not understood is
// refused, never read as none.
func readStatsQuery(r *http.Request) (statsQuery, error) {
	return readStatsQueryOf(r, statsParameters,
		"a parameter the statistics do not take is given; they take window, repository, tier and compare")
}

// readStatsQueryOf is readStatsQuery for a route that takes params, refusing any other with refusal.
func readStatsQueryOf(r *http.Request, params []Parameter, refusal string) (statsQuery, error) {
	v := r.URL.Query()
	for k, vals := range v {
		if len(vals) != 1 {
			return statsQuery{}, errors.New("a parameter is given more than once")
		}
		if !slices.ContainsFunc(params, func(p Parameter) bool { return p.Name == k }) {
			return statsQuery{}, errors.New(refusal)
		}
	}

	q := statsQuery{window: defaultStatsWindow}
	if s, ok := given(v, "window"); ok {
		q.window = s
	}

	span, ok := statsWindows[q.window]
	if !ok {
		return statsQuery{}, errors.New("window must be 24h, 7d or 30d")
	}
	q.span = span

	if s, ok := given(v, "repository"); ok {
		if !validRepository(s) {
			return statsQuery{}, errors.New("repository must be owner/name")
		}
		q.repository = s
	}
	if s, ok := given(v, "tier"); ok {
		q.tier = s
	}
	if s, ok := given(v, "compare"); ok {
		if s != "before" {
			return statsQuery{}, errors.New("compare must be before")
		}
		q.compare = true
	}

	return q, nil
}

// jobStats answers the statistics of the jobs the grant sees.
func (a *API) jobStats(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	q, err := readStatsQuery(r)
	if err != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, err.Error())

		return
	}

	// A PERSON IS COUNTED BY WHO THEY ARE, every session of theirs together: by GitHub's id where
	// they count as a GitHub person (a login renamed, or an issuer's subject linked to it, is
	// the same person), and by their issuer's subject otherwise. Past the people a minute can
	// count, one not yet counted is refused rather than let through uncounted.
	if !a.stats.people.take(personKey(g)) {
		a.writeRefusal(w, refuseStatsTooMany)

		return
	}

	// THE WINDOW BEFORE, begun beside this one so the two are read at once. Its answer is sent
	// to a channel with room for it, so nothing waits on a request that has gone.
	var before chan beforeAnswer
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	if q.compare {
		before = make(chan beforeAnswer, 1)
		go func() {
			read, err := a.before.readBack(ctx, "before:"+q.window, q.span, q.span,
				func(ctx context.Context, since, until time.Time) (beforeFacts, bool, error) {
					earliest, recorded, err := a.jobs.EarliestStart(ctx)
					if err != nil {
						return beforeFacts{}, false, err
					}
					facts, partial, err := a.jobs.Facts(ctx, since, until)

					return beforeFacts{facts: facts, earliest: earliest, recorded: recorded}, partial, err
				})
			before <- beforeAnswer{read: read, err: err}
		}()
	}

	// A CLOSURE, never the method value: a.jobs is read inside the shared read's goroutine,
	// whose recover answers a panic in it as could-not-tell.
	read, err := a.stats.read(r.Context(), q.window, q.span,
		func(ctx context.Context, since, until time.Time) ([]alloc.JobFact, bool, error) {
			return a.jobs.Facts(ctx, since, until)
		})
	switch {
	case r.Context().Err() != nil:
		return
	case err != nil:
		a.writeRefusal(w, refuseStatsUnreadable)

		return
	}

	// A WINDOW CUT BY EVERY REPOSITORY'S JOBS IS READ AGAIN AS THE CALLER'S OWN, so neither their
	// figures nor whether they are partial say anything of another's jobs.
	if read, err = ownRead(r.Context(), a.readScopeOf(g), read, a.stats.computing, a.jobs.ScopedFacts); err != nil {
		if r.Context().Err() == nil {
			a.writeRefusal(w, refuseStatsUnreadable)
		}

		return
	}

	// NO WAIT WHERE IT CANNOT COMPARE: a partial window is said partial whatever the one before.
	var got *beforeAnswer
	if q.compare && !read.partial {
		grace := time.NewTimer(beforeGrace)
		select {
		case b := <-before:
			got = &b
		case <-grace.C:
			// NOT IN TIME, which is not unreadable: the read goes on for whoever asks next.
			stop()
		case <-r.Context().Done():
			grace.Stop()

			return
		}
		grace.Stop()
	}
	// THE WINDOW BEFORE THE SAME: one cut by every repository's jobs is read again as the
	// caller's own, into this request's copy alone.
	// WITHIN ITS OWN GRACE, so a window before that must be read again never holds back a current
	// answer already in hand: not in time is said as it is for the shared read.
	if got != nil && got.err == nil && got.read.partial {
		ctx, cancel := context.WithTimeout(r.Context(), beforeGrace)
		facts := windowRead[[]alloc.JobFact]{value: got.read.value.facts, partial: true, since: got.read.since,
			until: got.read.until, readAt: got.read.readAt}
		own, err := ownRead(ctx, a.readScopeOf(g), facts, a.stats.computing, a.jobs.ScopedFacts)
		cancel()
		switch {
		case r.Context().Err() != nil:
			return
		case errors.Is(err, context.DeadlineExceeded):
			got = nil
		case err != nil:
			got.err = err
		default:
			got.read.value.facts, got.read.partial = own.value, own.partial
		}
	}

	// A FEW AT ONCE: each request walks the whole shared read, and a person may send all thirty
	// of theirs together. A caller that has gone is answered nothing.
	select {
	case a.stats.computing <- struct{}{}:
	case <-r.Context().Done():
		return
	}

	out := func() JobStats {
		// GIVEN BACK ON EVERY PATH: four places lost to panics would hold the statistics and the
		// trends alike.
		defer func() { <-a.stats.computing }()

		out := a.statsFor(g, q, read)
		if q.compare {
			out.Before = a.beforeOf(g, q, read, got)
		}

		return out
	}()

	WriteJSON(w, http.StatusOK, out)
}

// beforeOf is the window before as the caller may see it: its figures only where the two
// windows compare, and otherwise which of the reasons they do not.
func (a *API) beforeOf(g *webauth.Grant, q statsQuery, read statsRead, got *beforeAnswer) *StatsBefore {
	switch {
	case read.partial:
		return &StatsBefore{State: BeforePartial, Tiers: []TierStats{}}
	case got == nil:
		return &StatsBefore{State: BeforeNotInTime, Tiers: []TierStats{}}
	case got.err != nil:
		return &StatsBefore{State: BeforeUnreadable, Tiers: []TierStats{}}
	}

	b := got.read
	out := &StatsBefore{Since: b.since.Format(time.RFC3339), Until: b.until.Format(time.RFC3339), Tiers: []TierStats{}}
	switch {
	case b.partial:
		out.State = BeforePartial
	case !b.value.recorded || b.value.earliest.After(b.since):
		out.State = BeforeUnrecorded
	default:
		out.State = BeforeCompared
		// THE CALLER'S AUTHORISATION FIRST, as for this window, by the same grant and query.
		facts := windowRead[[]alloc.JobFact]{value: b.value.facts, partial: b.partial, since: b.since,
			until: b.until, readAt: b.readAt}
		out.Tiers = tiersOf(a.seenFacts(g, q, facts))
	}

	return out
}

// statsFor is the figures of the jobs in read that the grant sees and the caller asked for.
func (a *API) statsFor(g *webauth.Grant, q statsQuery, read statsRead) JobStats {
	return statsOf(q.window, read, a.seenFacts(g, q, read))
}

// seenFacts is the jobs of a shared read the grant sees and the caller asked for: THE CALLER'S
// AUTHORISATION FIRST, then their narrowing, row by row. The shared read is every repository's,
// and nothing of a job they may not see reaches a figure, an exemplar or a trend. It is never
// changed, so a caller's rows point into it rather than copy it.
func (a *API) seenFacts(g *webauth.Grant, q statsQuery, read statsRead) []*alloc.JobFact {
	admit := a.admitJobs(g)
	var seen []*alloc.JobFact
	for i := range read.value {
		f := &read.value[i]
		if admit(f.Admission) && (q.repository == "" || strings.EqualFold(f.Repo, q.repository)) &&
			(q.tier == "" || f.Tier == q.tier) {
			seen = append(seen, f)
		}
	}

	return seen
}

// statsOf is the figures of the jobs seen, from a read.
func statsOf(window string, read statsRead, seen []*alloc.JobFact) JobStats {
	out := JobStats{Window: window, Since: read.since.Format(time.RFC3339), Until: read.until.Format(time.RFC3339),
		Partial: read.partial, Tiers: []TierStats{}, SlowestWorkflows: []WorkflowStats{},
		HistogramEdgesMillis: make([]int64, 0, len(histogramEdges))}
	for _, e := range histogramEdges {
		out.HistogramEdgesMillis = append(out.HistogramEdgesMillis, e.Milliseconds())
	}

	out.Tiers = tiersOf(seen)

	byWorkflow := map[string][]*alloc.JobFact{}
	for _, f := range seen {
		// A WORKFLOW NOT RECORDED is no workflow to name.
		if f.Workflow() != "" {
			byWorkflow[f.Workflow()] = append(byWorkflow[f.Workflow()], f)
		}
	}

	for workflow, facts := range byWorkflow {
		run := runsOf(facts)
		if run.Count == 0 {
			continue
		}
		out.SlowestWorkflows = append(out.SlowestWorkflows, WorkflowStats{Workflow: workflow, Jobs: len(facts),
			Run: percentilesOf(run)})
	}
	slices.SortFunc(out.SlowestWorkflows, func(x, y WorkflowStats) int {
		return cmp.Or(cmp.Compare(*y.Run.P90Millis, *x.Run.P90Millis), cmp.Compare(x.Workflow, y.Workflow))
	})
	if len(out.SlowestWorkflows) > slowestWorkflows {
		out.SlowestWorkflows = out.SlowestWorkflows[:slowestWorkflows]
	}

	return out
}

// tiersOf is the figures of each tier of the jobs seen, by tier.
func tiersOf(seen []*alloc.JobFact) []TierStats {
	byTier := map[string][]*alloc.JobFact{}
	for _, f := range seen {
		byTier[f.Tier] = append(byTier[f.Tier], f)
	}

	out := make([]TierStats, 0, len(byTier))
	for tier, facts := range byTier {
		out = append(out, tierStatsOf(tier, facts))
	}
	slices.SortFunc(out, func(x, y TierStats) int { return cmp.Compare(x.Tier, y.Tier) })

	return out
}

// runsOf is the run time of each job whose run is recorded, by alloc's rule.
func runsOf(facts []*alloc.JobFact) alloc.DurationSummary {
	return alloc.SummarizeDurations(runSamples(facts))
}

func runSamples(facts []*alloc.JobFact) []alloc.Exemplar {
	samples := make([]alloc.Exemplar, 0, len(facts))
	for _, f := range facts {
		if d, ok := f.Duration(); ok {
			samples = append(samples, alloc.Exemplar{Value: d, Lease: f.LeaseID})
		}
	}

	return samples
}

// histogramOf counts samples by histogramEdges.
func histogramOf(samples []alloc.Exemplar) []int {
	out := make([]int, len(histogramEdges)+1)
	for _, e := range samples {
		i, _ := slices.BinarySearchFunc(histogramEdges, e.Value, func(edge, v time.Duration) int {
			// AN EDGE BEGINS ITS BUCKET: a value on it is counted after it.
			if edge <= v {
				return -1
			}

			return 1
		})
		out[i]++
	}

	return out
}

func tierStatsOf(tier string, facts []*alloc.JobFact) TierStats {
	out := TierStats{Tier: tier, Jobs: len(facts)}

	waits := make([]alloc.Exemplar, 0, len(facts))
	var used, charged, vcpuHours float64
	for _, f := range facts {
		if d, ok := f.Wait().Wait(); ok {
			waits = append(waits, alloc.Exemplar{Value: d, Lease: f.LeaseID})
		}
		if d, ok := f.Duration(); ok && f.VCPU > 0 {
			vcpuHours += float64(f.VCPU) * d.Hours()
			out.VCPUJobs++
		}
		// WHAT ITS HOST MEASURED, over the window it measured, and nothing for a job it did not:
		// an unmeasured job's zeros are not idle.
		if u := f.Usage; u != nil && u.Measured(alloc.UsageCPU) && f.VCPU > 0 && u.WindowMillis > 0 {
			used += float64(u.CPUUserMicros + u.CPUSystemMicros)
			charged += float64(f.VCPU) * float64(u.WindowMillis) * 1000
			out.CPUMeasured++
		}
	}

	runs := runSamples(facts)
	out.Wait = percentilesOf(alloc.SummarizeDurations(waits))
	out.Run = percentilesOf(alloc.SummarizeDurations(runs))
	out.WaitHistogram, out.RunHistogram = histogramOf(waits), histogramOf(runs)
	if out.CPUMeasured > 0 && charged > 0 {
		ratio := used / charged
		out.CPUUsed = &ratio
	}
	if out.VCPUJobs > 0 {
		out.VCPUHours = &vcpuHours
	}

	return out
}

func percentilesOf(s alloc.DurationSummary) Percentiles {
	out := Percentiles{Count: s.Count}
	if s.Count == 0 {
		return out
	}

	ms := func(e alloc.Exemplar) *int64 {
		v := e.Value.Milliseconds()

		return &v
	}
	out.P50Millis, out.P50Lease = ms(s.P50), s.P50.Lease
	out.P90Millis, out.P90Lease = ms(s.P90), s.P90.Lease
	out.P99Millis, out.P99Lease = ms(s.P99), s.P99.Lease

	return out
}
