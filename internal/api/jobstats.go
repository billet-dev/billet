package api

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/webauth"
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
	statsPerMinute   = 30
	slowestWorkflows = 10
	statsReadBudget  = 30 * time.Second
)

var statsParameters = []Parameter{
	{Name: "window", Description: "the jobs that started in the last 24h, 7d or 30d; default 7d"},
	{Name: "repository", Description: "only this repository, owner/name, compared without case"},
	{Name: "tier", Description: "only this tier"},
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
	// Partial says the window held more jobs than one read takes, so its oldest are left
	// out of every figure.
	Partial bool        `json:"partial"`
	Tiers   []TierStats `json:"tiers"`
	// SlowestWorkflows are the workflows whose runs took longest at p90, at most ten, the
	// slowest first.
	SlowestWorkflows []WorkflowStats `json:"slowest_workflows"`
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
	// jobs whose run is recorded.
	VCPUHours float64 `json:"vcpu_hours"`
	// CPUUsed is the CPU its jobs used over the CPU their leases were charged for, across
	// the CPUMeasured jobs whose host measured CPU, each over the window its host measured:
	// null when none was measured, never zero. The job's VMM's own threads count, so it
	// can pass 1.
	CPUUsed     *float64 `json:"cpu_used"`
	CPUMeasured int      `json:"cpu_measured"`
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

// statsRead is one read of a window: every job that started in it, every repository's.
type statsRead struct {
	facts   []alloc.JobFact
	partial bool
	since   time.Time
	until   time.Time
}

// sharedStats reads each window once for every caller, at most once a minute: a window
// is up to 200,000 rows, and any signed-in browser may ask for one. A read in flight is
// shared by single flight; one that failed is kept by nobody.
type sharedStats struct {
	now    func() time.Time
	group  singleflight.Group
	mu     sync.Mutex
	held   map[string]statsRead
	people perPerson
}

func newSharedStats(now func() time.Time) *sharedStats {
	return &sharedStats{now: now, held: map[string]statsRead{},
		people: perPerson{now: now, span: time.Minute, limit: statsPerMinute}}
}

// errStatsPanic is a read that panicked, answered as could-not-tell.
var errStatsPanic = errors.New("api: the statistics' read panicked")

// read is window's read, from the last minute or made now.
func (s *sharedStats) read(ctx context.Context, jobs Jobs, window string, span time.Duration) (statsRead, error) {
	s.mu.Lock()
	r, ok := s.held[window]
	s.mu.Unlock()

	if ok && s.now().Sub(r.until) < statsShared {
		return r, nil
	}

	// A WAITER LEAVES AT ITS OWN CONTEXT, and the read runs under a bound of its own, never one
	// caller's, so one caller that gives up fails nobody else. A panic in the read is
	// recovered inside it: single flight raises one on a goroutine nothing recovers.
	ch := s.group.DoChan(window, func() (out any, err error) {
		defer func() {
			if p := recover(); p != nil {
				out, err = nil, errStatsPanic
			}
		}()

		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statsReadBudget)
		defer cancel()

		until := s.now().UTC()
		since := until.Add(-span)

		facts, partial, err := jobs.Facts(rctx, since, until)
		if err != nil {
			return nil, err
		}

		read := statsRead{facts: facts, partial: partial, since: since, until: until}

		s.mu.Lock()
		s.held[window] = read
		s.mu.Unlock()

		return read, nil
	})

	select {
	case <-ctx.Done():
		return statsRead{}, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return statsRead{}, res.Err
		}

		read, ok := res.Val.(statsRead)
		if !ok {
			return statsRead{}, errStatsPanic
		}

		return read, nil
	}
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
}

// readStatsQuery reads a statistics request. A parameter given at all and not understood is
// refused, never read as none.
func readStatsQuery(r *http.Request) (statsQuery, error) {
	v := r.URL.Query()
	for k, vals := range v {
		if len(vals) != 1 {
			return statsQuery{}, errors.New("a parameter is given more than once")
		}
		if !slices.ContainsFunc(statsParameters, func(p Parameter) bool { return p.Name == k }) {
			return statsQuery{}, errors.New("a parameter the statistics do not take is given; they take window, repository and tier")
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

	return q, nil
}

// jobStats answers the statistics of the jobs the grant sees.
func (a *API) jobStats(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	q, err := readStatsQuery(r)
	if err != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, err.Error())

		return
	}

	// A PERSON IS COUNTED BY WHO THEY ARE, every session of theirs together; past the people a
	// minute can count, one not yet counted is refused rather than let through uncounted.
	if !a.stats.people.take(g.Principal.Issuer + "\x00" + g.Principal.Subject) {
		a.writeRefusal(w, refuseStatsTooMany)

		return
	}

	read, err := a.stats.read(r.Context(), a.jobs, q.window, q.span)
	if err != nil {
		a.writeRefusal(w, refuseStatsUnreadable)

		return
	}

	// THE CALLER'S AUTHORISATION FIRST, then their narrowing, row by row: the shared read is
	// every repository's, and nothing of a job they may not see reaches a figure or an
	// exemplar.
	scope := g.Scope()
	seen := make([]alloc.JobFact, 0, len(read.facts))
	for i := range read.facts {
		f := &read.facts[i]
		if scope.Sees(f.Repo) && (q.repository == "" || strings.EqualFold(f.Repo, q.repository)) &&
			(q.tier == "" || f.Tier == q.tier) {
			seen = append(seen, *f)
		}
	}

	WriteJSON(w, http.StatusOK, statsOf(q.window, read, seen))
}

// statsOf is the figures of the jobs seen, from a read.
func statsOf(window string, read statsRead, seen []alloc.JobFact) JobStats {
	out := JobStats{Window: window, Since: read.since.Format(time.RFC3339), Until: read.until.Format(time.RFC3339),
		Partial: read.partial, Tiers: []TierStats{}, SlowestWorkflows: []WorkflowStats{}}

	byTier := map[string][]*alloc.JobFact{}
	byWorkflow := map[string][]*alloc.JobFact{}
	for i := range seen {
		f := &seen[i]
		byTier[f.Tier] = append(byTier[f.Tier], f)
		byWorkflow[f.Workflow()] = append(byWorkflow[f.Workflow()], f)
	}

	for tier, facts := range byTier {
		out.Tiers = append(out.Tiers, tierStatsOf(tier, facts))
	}
	slices.SortFunc(out.Tiers, func(x, y TierStats) int { return cmp.Compare(x.Tier, y.Tier) })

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

// runsOf is the run time of each job whose run is recorded, by alloc's rule.
func runsOf(facts []*alloc.JobFact) alloc.DurationSummary {
	samples := make([]alloc.Exemplar, 0, len(facts))
	for _, f := range facts {
		if d, ok := f.Duration(); ok {
			samples = append(samples, alloc.Exemplar{Value: d, Lease: f.LeaseID})
		}
	}

	return alloc.SummarizeDurations(samples)
}

func tierStatsOf(tier string, facts []*alloc.JobFact) TierStats {
	out := TierStats{Tier: tier, Jobs: len(facts)}

	waits := make([]alloc.Exemplar, 0, len(facts))
	var used, charged float64
	for _, f := range facts {
		if d, ok := f.Wait().Wait(); ok {
			waits = append(waits, alloc.Exemplar{Value: d, Lease: f.LeaseID})
		}
		if d, ok := f.Duration(); ok && f.VCPU > 0 {
			out.VCPUHours += float64(f.VCPU) * d.Hours()
		}
		// WHAT ITS HOST MEASURED, over the window it measured, and nothing for a job it did not:
		// an unmeasured job's zeros are not idle.
		if u := f.Usage; u != nil && u.Measured(alloc.UsageCPU) && f.VCPU > 0 && u.WindowMillis > 0 {
			used += float64(u.CPUUserMicros + u.CPUSystemMicros)
			charged += float64(f.VCPU) * float64(u.WindowMillis) * 1000
			out.CPUMeasured++
		}
	}

	out.Wait = percentilesOf(alloc.SummarizeDurations(waits))
	out.Run = percentilesOf(runsOf(facts))
	if out.CPUMeasured > 0 && charged > 0 {
		ratio := used / charged
		out.CPUUsed = &ratio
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
