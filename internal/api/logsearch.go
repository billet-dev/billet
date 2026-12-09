package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/webauth"
)

// The windows a search of the logs reads, by the word a request names one with: a search is of
// the jobs the caller may see that started in it, as the statistics read them.
var logSearchWindows = []string{"24h", "7d"}

const defaultLogSearchWindow = "24h"

// A search's bounds: how many one person asks a minute; how many run at once, one a person's;
// the most matches it counts, past which it says at least; the lines it answers by default and
// at most; the longest query; and how long it reads lines' text back from their nodes, in all
// and of one job.
const (
	logSearchPerMinute   = 10
	logSearchAtOnce      = 2
	logSearchOfPerson    = 1
	LogSearchMaxMatches  = 10_000
	logSearchDefaultHits = 50
	logSearchMaxHits     = 100
	logSearchMaxQuery    = 256
	logSearchTextBudget  = 10 * time.Second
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
}

// LogSearchFound is what a search found, newest first, each line once.
type LogSearchFound struct {
	Hits    []FoundLine
	Matches int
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
	// stopped counting at its bound. Partial says a bound stopped it first: the window held
	// more jobs than one read takes, or the search read as many of their rows as one search
	// reads, or ran out of its time.
	Matches int             `json:"matches"`
	AtLeast bool            `json:"at_least"`
	Partial bool            `json:"partial"`
	Lines   []LogSearchLine `json:"lines"`
}

// LogSearchLine is one matching line: WHAT THE JOB WROTE, as Text, or why it is not read
// (Unread: node_away, its node cannot be asked now; not_held, its node no longer keeps the
// job's log; unreadable; not_in_time, the search's time to read text ran out; busy, every
// place to ask nodes was taken), and whose it is. The step's name is the runner's, which the
// job could have written.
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
// other job's, so nothing of a job the caller may not see reaches a line, a count, a bound
// or the time the search takes.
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

	jobs, ok := a.searchedJobs(r.Context(), g, q, read)
	if !ok {
		return
	}

	release, refusal := a.logs.searching.take(r.Context(), personKey(g))
	if release == nil {
		if refusal != nil {
			a.writeRefusal(w, refusal)
		}

		return
	}

	leases := make(map[string]bool, len(jobs))
	for lease := range jobs {
		leases[lease] = true
	}

	found, err := a.logs.logs.Search(r.Context(), LogSearchSpec{Query: q.q, Since: read.since, Leases: leases,
		Level: q.level, MaxMatches: LogSearchMaxMatches, MaxHits: q.limit})
	release()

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

	out := LogSearch{Notice: LogNotice, Window: q.window, Since: read.since.Format(time.RFC3339),
		Until: read.until.Format(time.RFC3339), Matches: found.Matches,
		AtLeast: found.Matches >= LogSearchMaxMatches, Partial: read.partial || found.Cut,
		Lines: make([]LogSearchLine, 0, len(found.Hits))}
	for _, h := range found.Hits {
		f, ok := jobs[h.Lease]
		if !ok {
			// A LINE OF A JOB NOT ASKED FOR is the reader's error, and never answered.
			continue
		}
		out.Lines = append(out.Lines, LogSearchLine{Lease: h.Lease, Repository: f.Repo, Workflow: f.Workflow(),
			Job: f.JobName, Line: h.Line, Level: h.Level, Step: h.Step, StepName: h.StepName,
			ReceivedAt: h.ReceivedAt.UTC().Format(time.RFC3339)})
	}

	a.searchText(r.Context(), g, out.Lines)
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

	seen := seenFacts(g, statsQuery{window: q.window, repository: q.repository, span: q.span}, read)
	jobs := make(map[string]*alloc.JobFact, len(seen))
	for _, f := range seen {
		jobs[f.LeaseID] = f
	}

	return jobs, true
}

// searchText reads back each line's text, a job at a time, from the node that ran it, through
// the reads a job's own lines take, under one place among those that ask nodes and a budget
// in all and for each job: what is not read says why, from a closed set, and is never a line
// that does not exist.
func (a *API) searchText(ctx context.Context, g *webauth.Grant, lines []LogSearchLine) {
	if len(lines) == 0 {
		return
	}

	release, refusal := a.logs.asking.take(ctx, personKey(g))
	if release == nil {
		why := "busy"
		if refusal == nil {
			why = "not_in_time"
		}
		for i := range lines {
			lines[i].Unread = why
		}

		return
	}
	defer release()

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

	for _, lease := range order {
		at := byLease[lease]
		if ctx.Err() != nil {
			for _, i := range at {
				lines[i].Unread = "not_in_time"
			}

			continue
		}
		a.leaseText(ctx, g, lease, lines, at)
	}
}

// leaseText reads one job's lines' text: one read where they lie within a read's bound of each
// other, else one a line.
func (a *API) leaseText(ctx context.Context, g *webauth.Grant, lease string, lines []LogSearchLine, at []int) {
	ctx, cancel := context.WithTimeout(ctx, logSearchTextOfJob)
	defer cancel()

	first, last := lines[at[0]].Line, lines[at[0]].Line
	for _, i := range at {
		first, last = min(first, lines[i].Line), max(last, lines[i].Line)
	}

	ranges := [][2]int64{{first, last}}
	if last-first >= MaxLogLines {
		ranges = ranges[:0]
		for _, i := range at {
			ranges = append(ranges, [2]int64{lines[i].Line, lines[i].Line})
		}
	}

	text := map[int64]string{}
	why := ""
	for _, rg := range ranges {
		got, err := a.logs.logs.Lines(ctx, lease, g.Scope().Sees, rg[0], rg[1])
		switch {
		case ctx.Err() != nil:
			why = "not_in_time"
		case errors.Is(err, ErrLogNodeAway):
			why = "node_away"
		case err != nil:
			why = "unreadable"
		case !got.Held:
			why = "not_held"
		}
		if why != "" {
			break
		}
		for _, l := range got.Lines {
			text[l.Line] = l.Text
		}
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
}
