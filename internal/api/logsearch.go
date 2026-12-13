package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/webauth"
)

// The windows a search of the logs reads, by the word a request names one with: a search is of
// the jobs the caller may see that started in it, as the statistics read them.
var logSearchWindows = []string{"24h", "7d"}

const defaultLogSearchWindow = "24h"

// A search's bounds: how many one person asks a minute; how many run at once, one a person's,
// each holding its place through reading its lines' text, so a search never takes a place a
// job's own log reads wait on; the most matches it counts, at which it says at least; the
// lines it answers by default and at most; the longest query; and how long it reads lines'
// text back from their nodes, in all and of one job. With the shared read's 30 s, a place's
// 5 s wait and the reader's 12 s, a search is answered inside the edge's 60 s write bound.
const (
	logSearchPerMinute   = 10
	logSearchAtOnce      = 2
	logSearchOfPerson    = 1
	LogSearchMaxMatches  = 10_000
	logSearchDefaultHits = 50
	logSearchMaxHits     = 100
	logSearchMaxQuery    = 256
	logSearchTextBudget  = 8 * time.Second
	logSearchTextOfJob   = 3 * time.Second
)

var logSearchParameters = []Parameter{
	{Name: "q", Description: "the terms a line must hold, a phrase in double quotes, a term to exclude after a minus; " +
		"each at least three characters", Required: true},
	{Name: "window", Description: "the jobs that started in the last 24h (default) or 7d"},
	{Name: "repository", Description: "only this repository, owner/name, compared without case"},
	{Name: "level", Description: "only lines read as error, warning or other"},
	{Name: "limit", Description: "how many lines to answer, 1 to 100; default 50", Format: "int32"},
}

// ErrLogQuery says the index cannot search a query: its words say why, and it is the caller's
// to change, never could-not-tell.
var ErrLogQuery = errors.New("a query the log index cannot search")

// ErrLogIndexAbsent says this control plane holds no log index to search: could-not-tell,
// never no matches.
var ErrLogIndexAbsent = errors.New("api: this control plane holds no log index")

// LogSearchSpec is one search of the index, of the leases the caller was admitted to alone.
type LogSearchSpec struct {
	// Query is the person's query, which the reader parses.
	Query string
	// Since is the window's start: no day of the index before it is read, and no line that
	// reached the control plane before it is a match.
	Since time.Time
	// Leases are the only jobs searched.
	Leases map[string]bool
	// Level is error, warning or other, or empty for every line.
	Level string
	// MaxMatches is the most matches counted, past which the search stops; MaxHits the most
	// answered.
	MaxMatches, MaxHits int
	// Bucket, where it is positive, is how long each of the window's stretches is, from Since to
	// Until, each match counted in the stretch it reached the control plane in (Count).
	Bucket time.Duration
	Until  time.Time
}

// Buckets is how many stretches of Bucket the window holds, none where no Bucket is asked.
func (s LogSearchSpec) Buckets() int {
	if s.Bucket <= 0 || !s.Until.After(s.Since) {
		return 0
	}

	return int((s.Until.Sub(s.Since) + s.Bucket - 1) / s.Bucket)
}

// Count counts a match that reached the control plane at at into counts, which holds Buckets
// stretches: in its own stretch, one that reached it after the window's end in the last, so every
// match counted is in exactly one.
func (s LogSearchSpec) Count(counts []int, at time.Time) {
	if len(counts) == 0 {
		return
	}
	i := int(at.Sub(s.Since) / s.Bucket)
	counts[max(0, min(i, len(counts)-1))]++
}

// LogSearchFound is what a search found, newest first, each line once.
type LogSearchFound struct {
	Hits    []FoundLine
	Matches int
	// Counts is the matches counted, stretch by stretch of the spec's Bucket (LogSearchSpec.Count).
	Counts []int
	// Cut says the search's own bound or budget stopped it before it read every row of the
	// leases' jobs.
	Cut bool
}

// FoundLine is one line the index says matched.
type FoundLine struct {
	Lease      string
	Line       int64
	Level      string
	Step       int64
	StepName   string
	ReceivedAt time.Time
}

// LogSearch is what a search of the logs of the jobs the caller may see found: the lines that
// matched, newest first, each with the text its node gave back or why there is none. Every
// count is over the jobs the caller may see and nothing else.
type LogSearch struct {
	Notice string `json:"notice"`
	// Window is the window asked for, and Since and Until its ends: the jobs searched are those
	// the caller may see that started in it.
	Window string `json:"window"`
	Since  string `json:"since"`
	Until  string `json:"until"`
	// Matches counts the lines that matched, past those answered; AtLeast says the search
	// stopped counting at its bound. Partial says the search may have missed lines: the
	// window held more of the deployment's jobs than one read takes (as the statistics say
	// it, the deployment's), or the search matched as many of their rows as one search
	// reads, or ran out of its time, or the index holds no day as early as the window's
	// start.
	Matches int  `json:"matches"`
	AtLeast bool `json:"at_least"`
	// MatchesInexact says Matches may be no exact count of what the caller may see (#519): it may count
	// lines of a job found, once its lines were read, to be one the caller may no longer see, whose lines
	// are left out, or of a job admitted by its recorded name alone, which may since have been proved
	// another repository's.
	MatchesInexact bool            `json:"matches_inexact"`
	Partial        bool            `json:"partial"`
	Lines          []LogSearchLine `json:"lines"`
	// Histogram is the matches counted, stretch by stretch of the window, by when each line reached
	// the control plane: an hour of a day, six hours of a week. Where the search stopped counting
	// (AtLeast) or is partial, any stretch may hold more than it says: the search reads the index in
	// its own order, which is not when the lines arrived, and a job left out may have written in any.
	Histogram LogHistogram `json:"histogram"`
}

// LogHistogram is a search's matches counted by stretch: BucketMillis each, the first from the
// window's start, the last holding any line that reached the control plane after its end; Counts
// add up to Matches.
type LogHistogram struct {
	BucketMillis int64 `json:"bucket_ms"`
	Counts       []int `json:"counts" nullable:"false"`
}

// LogSearchLine is one matching line: WHAT THE JOB WROTE, as Text, or why it is not read
// (Unread: node_away, its node cannot be asked now; not_held, its node no longer keeps the
// job's log; unreadable; not_in_time, the search's time to read text ran out), and whose it
// is. The step's name is the runner's, which the job could have written.
type LogSearchLine struct {
	Lease      string `json:"lease"`
	Repository string `json:"repository"`
	Workflow   string `json:"workflow"`
	Job        string `json:"job"`
	Line       int64  `json:"line"`
	Level      string `json:"level"`
	Step       int64  `json:"step"`
	StepName   string `json:"step_name"`
	ReceivedAt string `json:"received_at"`
	Text       string `json:"text"`
	Unread     string `json:"unread"`
}

var (
	refuseLogSearchTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"too many searches of jobs' logs just now; try again in a minute"}
	refuseLogSearchUnreadable = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the jobs' logs could not be searched; try again"}
	refuseLogSearchBusy = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"other searches of jobs' logs are under way just now; try again"}
	refuseLogSearchOwnShare = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"you have a search of jobs' logs under way; try again when it has ended"}
)

// logSearchQuery is a search request, read and checked.
type logSearchQuery struct {
	q, window, repository, level string
	span                         time.Duration
	limit                        int
}

func readLogSearchQuery(r *http.Request) (logSearchQuery, error) {
	v := r.URL.Query()
	for k, vals := range v {
		if len(vals) != 1 {
			return logSearchQuery{}, errors.New("a parameter is given more than once")
		}
		if !slices.ContainsFunc(logSearchParameters, func(p Parameter) bool { return p.Name == k }) {
			return logSearchQuery{}, errors.New("a parameter a search does not take is given; it takes q, window, " +
				"repository, level and limit")
		}
	}

	q := logSearchQuery{window: defaultLogSearchWindow, limit: logSearchDefaultHits}
	s, ok := given(v, "q")
	switch {
	case !ok || strings.TrimSpace(s) == "":
		return logSearchQuery{}, errors.New("q is required")
	case len(s) > logSearchMaxQuery:
		return logSearchQuery{}, errors.New("q is longer than 256 bytes")
	}
	q.q = s

	if s, ok := given(v, "window"); ok {
		q.window = s
	}
	if !slices.Contains(logSearchWindows, q.window) {
		return logSearchQuery{}, errors.New("window must be 24h or 7d")
	}
	q.span = statsWindows[q.window]

	if s, ok := given(v, "repository"); ok {
		if !validRepository(s) {
			return logSearchQuery{}, errors.New("repository must be owner/name")
		}
		q.repository = s
	}
	if s, ok := given(v, "level"); ok {
		if s != "error" && s != "warning" && s != "other" {
			return logSearchQuery{}, errors.New("level must be error, warning or other")
		}
		q.level = s
	}
	if s, ok := given(v, "limit"); ok {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > logSearchMaxHits {
			return logSearchQuery{}, errors.New("limit must be 1 to 100")
		}
		q.limit = n
	}

	return q, nil
}

// logSearch answers a search of the logs of the jobs the grant sees. THE CALLER'S JOBS FIRST:
// the leases searched are those of the statistics' shared read of the window that the grant
// sees, by the one filter the statistics count by, and the index reads their rows and no
// other job's, so nothing of a job the caller may not see reaches a line or a count, or
// the bound on matches.
func (a *API) logSearch(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	if a.logs == nil {
		a.writeRefusal(w, refuseLogsNotOffered)

		return
	}

	q, err := readLogSearchQuery(r)
	if err != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, err.Error())

		return
	}
	// A QUERY THE INDEX CANNOT SEARCH costs its caller nothing: no search of their minute, no
	// read and no place.
	if err := a.logs.logs.CheckQuery(q.q); err != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, err.Error())

		return
	}
	if !a.logs.searches.take(personKey(g)) {
		a.writeRefusal(w, refuseLogSearchTooMany)

		return
	}

	read, err := a.stats.read(r.Context(), q.window, q.span,
		func(ctx context.Context, since, until time.Time) ([]alloc.JobFact, bool, error) {
			return a.jobs.Facts(ctx, since, until)
		})
	switch {
	case r.Context().Err() != nil:
		return
	case err != nil:
		a.writeRefusal(w, refuseLogSearchUnreadable)

		return
	}

	// A WINDOW CUT BY EVERY REPOSITORY'S JOBS IS READ AGAIN AS THE CALLER'S OWN, so neither their
	// figures nor whether they are partial say anything of another's jobs.
	if read, err = ownRead(r.Context(), a.readScopeOf(g), read, a.stats.computing, a.jobs.ScopedFacts); err != nil {
		if r.Context().Err() == nil {
			a.writeRefusal(w, refuseLogSearchUnreadable)
		}

		return
	}

	jobs, ok := a.searchedJobs(r.Context(), g, q, read)
	if !ok {
		return
	}
	// NO JOB THE CALLER MAY SEE, NOTHING ASKED OF THE INDEX: an answer whole and empty, so whether
	// it is partial is never the index's word about other jobs' days.
	if len(jobs) == 0 {
		spec := LogSearchSpec{Since: read.since, Until: read.until, Bucket: trendBuckets[q.window]}
		WriteJSON(w, http.StatusOK, LogSearch{Notice: LogNotice, Window: q.window, Since: read.since.Format(time.RFC3339Nano),
			Until: read.until.Format(time.RFC3339Nano), Partial: read.partial, Lines: []LogSearchLine{},
			Histogram: LogHistogram{BucketMillis: spec.Bucket.Milliseconds(), Counts: make([]int, spec.Buckets())}})

		return
	}

	release, refusal := a.logs.searching.take(r.Context(), personKey(g))
	if release == nil {
		if refusal != nil {
			a.writeRefusal(w, refusal)
		}

		return
	}
	defer release()

	leases := make(map[string]bool, len(jobs))
	for lease := range jobs {
		leases[lease] = true
	}

	spec := LogSearchSpec{Query: q.q, Since: read.since, Leases: leases, Level: q.level,
		MaxMatches: LogSearchMaxMatches, MaxHits: q.limit, Bucket: trendBuckets[q.window], Until: read.until}
	found, err := a.logs.logs.Search(r.Context(), spec)

	switch {
	case r.Context().Err() != nil:
		return
	case errors.Is(err, ErrLogQuery):
		WriteError(w, http.StatusBadRequest, CodeBadRequest, err.Error())

		return
	case err != nil:
		a.writeRefusal(w, refuseLogSearchUnreadable)

		return
	}

	// A READER THAT ANSWERED A JOB NOT ASKED FOR, or counts that are not its matches over the window's
	// stretches, said nothing that can be believed, its counts least of all: could-not-tell.
	histogram, whole := matchHistogramOf(spec, found)
	if !whole {
		a.writeRefusal(w, refuseLogSearchUnreadable)

		return
	}
	for _, h := range found.Hits {
		if _, ok := jobs[h.Lease]; !ok {
			a.writeRefusal(w, refuseLogSearchUnreadable)

			return
		}
	}

	// THE WINDOW'S ENDS AND EACH LINE'S ARRIVAL TO THE NANOSECOND, so a client places a line in the
	// stretch the search counted it in.
	out := LogSearch{Notice: LogNotice, Window: q.window, Since: read.since.Format(time.RFC3339Nano),
		Until: read.until.Format(time.RFC3339Nano), Matches: found.Matches,
		AtLeast: found.Matches >= LogSearchMaxMatches, Partial: read.partial || found.Cut,
		Histogram: histogram, Lines: make([]LogSearchLine, 0, len(found.Hits))}
	for _, h := range found.Hits {
		f := jobs[h.Lease]
		out.Lines = append(out.Lines, LogSearchLine{Lease: h.Lease, Repository: f.Repo, Workflow: f.Workflow(),
			Job: f.JobName, Line: h.Line, Level: h.Level, Step: h.Step, StepName: h.StepName,
			ReceivedAt: h.ReceivedAt.UTC().Format(time.RFC3339Nano)})
	}

	var dropped bool
	out.Lines, dropped = a.searchText(r.Context(), g, out.Lines)
	// A COUNT A JOB ADMITTED BY ITS NAME ALONE CONTRIBUTED TO is no exact one: it may have been proved,
	// since it was read, to a repository the caller does not see.
	out.MatchesInexact = dropped || (found.Matches > 0 && nameAdmitted(jobs))
	if r.Context().Err() != nil {
		return
	}

	WriteJSON(w, http.StatusOK, out)
}

// searchedJobs is the jobs of a shared read the grant sees and the caller narrowed to, by
// lease, counted in one of the statistics' places. False is a caller that has gone.
func (a *API) searchedJobs(ctx context.Context, g *webauth.Grant, q logSearchQuery, read statsRead,
) (map[string]*alloc.JobFact, bool) {
	select {
	case a.stats.computing <- struct{}{}:
	case <-ctx.Done():
		return nil, false
	}
	defer func() { <-a.stats.computing }()

	seen := a.seenFacts(g, statsQuery{window: q.window, repository: q.repository, span: q.span}, read)
	jobs := make(map[string]*alloc.JobFact, len(seen))
	for _, f := range seen {
		jobs[f.LeaseID] = f
	}

	return jobs, true
}

// nameAdmitted says whether any of the jobs searched was admitted by its recorded name alone.
func nameAdmitted(jobs map[string]*alloc.JobFact) bool {
	for _, f := range jobs {
		if f.Admission.IDs == (alloc.RepositoryIDs{}) {
			return true
		}
	}

	return false
}

// searchText reads back each line's text, a job at a time, from the node that ran it, the job's
// lines in one read, within a budget in all and for each job, under the search's own place:
// what is not read says why, from a closed set, and is never a line that does not exist. A
// line whose job the caller may no longer see, or that the ledger no longer holds, is left out.
func (a *API) searchText(ctx context.Context, g *webauth.Grant, lines []LogSearchLine) ([]LogSearchLine, bool) {
	ctx, cancel := context.WithTimeout(ctx, logSearchTextBudget)
	defer cancel()

	var order []string
	byLease := map[string][]int{}
	for i := range lines {
		if _, ok := byLease[lines[i].Lease]; !ok {
			order = append(order, lines[i].Lease)
		}
		byLease[lines[i].Lease] = append(byLease[lines[i].Lease], i)
	}

	gone := map[string]bool{}
	for _, lease := range order {
		at := byLease[lease]
		if ctx.Err() != nil {
			for _, i := range at {
				lines[i].Unread = "not_in_time"
			}

			continue
		}
		gone[lease] = !a.leaseText(ctx, g, lease, lines, at)
	}

	dropped := false
	for _, g := range gone {
		dropped = dropped || g
	}

	return slices.DeleteFunc(lines, func(l LogSearchLine) bool { return gone[l.Lease] }), dropped
}

// leaseText reads one job's lines' text, in one read of its node; false is a job the caller
// may no longer see, or the ledger no longer holds.
func (a *API) leaseText(ctx context.Context, g *webauth.Grant, lease string, lines []LogSearchLine, at []int) bool {
	ctx, cancel := context.WithTimeout(ctx, logSearchTextOfJob)
	defer cancel()

	numbers := make([]int64, 0, len(at))
	for _, i := range at {
		numbers = append(numbers, lines[i].Line)
	}
	slices.Sort(numbers)
	numbers = slices.Compact(numbers)

	got, err := a.logs.logs.LinesAt(ctx, lease, a.admitJobs(g), numbers)
	why := ""
	switch {
	case errors.Is(err, alloc.ErrLeaseNotFound), errors.Is(err, jobrecord.ErrNotAdmitted):
		return false
	case ctx.Err() != nil:
		why = "not_in_time"
	case errors.Is(err, ErrLogNodeAway):
		why = "node_away"
	case err != nil:
		why = "unreadable"
	case !got.Held:
		why = "not_held"
	}

	text := map[int64]string{}
	for _, l := range got.Lines {
		text[l.Line] = l.Text
	}

	for _, i := range at {
		t, ok := text[lines[i].Line]
		switch {
		case why != "":
			lines[i].Unread = why
		case ok:
			lines[i].Text = t
		default:
			lines[i].Unread = "unreadable"
		}
	}

	return true
}

// matchHistogramOf is a reader's counts as the answer's histogram, and whether they are whole: matches
// within the search's bound, and one count for each of the window's stretches, each within what the
// matches leave, adding up to them; taken from what remains, so no sum of huge counts wraps to look
// whole.
func matchHistogramOf(spec LogSearchSpec, found LogSearchFound) (LogHistogram, bool) {
	if found.Matches < 0 || found.Matches > spec.MaxMatches || len(found.Counts) != spec.Buckets() {
		return LogHistogram{}, false
	}
	left := found.Matches
	for _, c := range found.Counts {
		if c < 0 || c > left {
			return LogHistogram{}, false
		}
		left -= c
	}
	if left != 0 {
		return LogHistogram{}, false
	}

	return LogHistogram{BucketMillis: spec.Bucket.Milliseconds(), Counts: slices.Clone(found.Counts)}, true
}
