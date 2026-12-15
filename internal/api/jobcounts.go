package api

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/webauth"
)

// The counts' bounds, the statistics' own: a window is shared by every caller for a
// minute and let go five minutes after, one person asks at most 30 times a minute, four
// requests count from a read at once, and one count may take 30 seconds.
func newSharedCounts(now func() time.Time) *sharedCounts {
	return newSharedRead[[]alloc.JobStateCount](now, statsShared, statsKept, statsPerMinute, statsComputing,
		statsReadBudget)
}

// countsWindows are the windows the counts take: the statistics' own, and the last hour and
// six, which a list of the newest jobs is read over (#519).
var countsWindows = map[string]time.Duration{"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour,
	"7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour}

// sharedCounts is the counts' shared read: every repository's groups of a window.
type sharedCounts = sharedRead[[]alloc.JobStateCount]

var countsParameters = []Parameter{
	{Name: "window", Description: "the jobs assigned in the last 1h, 6h, 24h, 7d or 30d; default 7d"},
	{Name: "repository", Description: "only this repository, owner/name, compared without case"},
	{Name: "tier", Description: "only this tier"},
}

// JobCounts is how many of the jobs the caller may see were assigned in a window, by
// their state and GitHub's result. A job is counted once, in the state the list says it is
// in; nothing of a job the caller may not see is counted.
type JobCounts struct {
	// Window is the window asked for, and Since and Until its ends, RFC 3339 in UTC: the
	// moment the read it was answered from was made, which every caller shares for a
	// minute.
	Window string `json:"window"`
	Since  string `json:"since"`
	Until  string `json:"until"`
	// Partial says the jobs the caller may see in the window are more than one read takes, so
	// their oldest may not be counted: every count is then at most the true one.
	Partial bool `json:"partial"`
	// Jobs is how many jobs are counted, every state together.
	Jobs int64 `json:"jobs"`
	// States are the counts, one a state and result, most first; a state and result no
	// job is in is not listed.
	States []StateCount `json:"states"`
}

// StateCount is how many jobs are in one state with one GitHub result: State is one of
// the list's words (waiting, running, finished, ended) and Result GitHub's, empty unless
// finished.
type StateCount struct {
	State  JobState `json:"state"`
	Result string   `json:"result"`
	Jobs   int64    `json:"jobs"`
}

var (
	refuseCountsTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"too many requests for counts just now; try again in a minute"}
	refuseCountsUnreadable = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the counts could not be read; try again"}
)

// jobCounts answers the counts of the jobs the grant sees.
func (a *API) jobCounts(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	q, err := readCountsQuery(r)
	if err != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, err.Error())

		return
	}

	// A PERSON IS COUNTED BY WHO THEY ARE, every session of theirs together, as the
	// statistics count them.
	if !a.counts.people.take(personKey(g)) {
		a.writeRefusal(w, refuseCountsTooMany)

		return
	}

	// A CLOSURE, never the method value: a.jobs is read inside the shared read's goroutine,
	// whose recover answers a panic in it as could-not-tell.
	read, err := a.counts.read(r.Context(), q.window, q.span,
		func(ctx context.Context, since, until time.Time) ([]alloc.JobStateCount, bool, error) {
			return a.jobs.Counts(ctx, since, until)
		})
	switch {
	case r.Context().Err() != nil:
		return
	case err != nil:
		a.writeRefusal(w, refuseCountsUnreadable)

		return
	}

	// A WINDOW CUT BY EVERY REPOSITORY'S JOBS IS READ AGAIN AS THE CALLER'S OWN, so neither their
	// figures nor whether they are partial say anything of another's jobs.
	if read, err = ownRead(r.Context(), a.readScopeOf(g), read, a.counts.computing, a.jobs.ScopedCounts); err != nil {
		if r.Context().Err() == nil {
			a.writeRefusal(w, refuseCountsUnreadable)
		}

		return
	}

	select {
	case a.counts.computing <- struct{}{}:
	case <-r.Context().Done():
		return
	}

	out := func() JobCounts {
		// GIVEN BACK ON EVERY PATH, as the statistics' places are.
		defer func() { <-a.counts.computing }()

		return a.countsFor(g, q, read)
	}()

	WriteJSON(w, http.StatusOK, out)
}

// readCountsQuery reads a counts request, as the statistics' are read: a parameter given
// at all and not understood is refused, never read as none.
func readCountsQuery(r *http.Request) (statsQuery, error) {
	v, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return statsQuery{}, errors.New("the query does not decode")
	}
	for k, vals := range v {
		if len(vals) != 1 {
			return statsQuery{}, errors.New("a parameter is given more than once")
		}
		if !slices.ContainsFunc(countsParameters, func(p Parameter) bool { return p.Name == k }) {
			return statsQuery{}, errors.New("a parameter the counts do not take is given; they take window, repository and tier")
		}
	}

	q := statsQuery{window: defaultStatsWindow}
	if s, ok := given(v, "window"); ok {
		q.window = s
	}

	span, ok := countsWindows[q.window]
	if !ok {
		return statsQuery{}, errors.New("window must be 1h, 6h, 24h, 7d or 30d")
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

// countsFor is the counts of the groups in read that the grant sees and the caller asked
// for.
func (a *API) countsFor(g *webauth.Grant, q statsQuery, read windowRead[[]alloc.JobStateCount]) JobCounts {
	out := JobCounts{Window: q.window, Since: read.since.Format(time.RFC3339), Until: read.until.Format(time.RFC3339),
		Partial: read.partial, States: []StateCount{}}

	// THE CALLER'S AUTHORISATION FIRST, then their narrowing, group by group: the shared
	// read is every repository's, and nothing of a group they may not see is counted.
	admit := a.admitJobs(g)
	byState := map[[2]string]int64{}
	for i := range read.value {
		c := &read.value[i]
		if !admit(c.Admission) || (q.repository != "" && !strings.EqualFold(c.Repo, q.repository)) ||
			(q.tier != "" && c.Tier != q.tier) {
			continue
		}

		// A RESULT IS ONLY A FINISHED JOB'S: by the one rule, a job with a result is finished.
		byState[[2]string{string(jobStateOf(c.Result, c.Concluded, c.Started)), c.Result}] += c.Jobs
		out.Jobs += c.Jobs
	}

	for k, n := range byState {
		out.States = append(out.States, StateCount{State: JobState(k[0]), Result: k[1], Jobs: n})
	}
	slices.SortFunc(out.States, func(a, b StateCount) int {
		return cmp.Or(cmp.Compare(b.Jobs, a.Jobs), strings.Compare(string(a.State), string(b.State)),
			strings.Compare(a.Result, b.Result))
	})

	return out
}
