package api

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/webauth"
)

var runParameters = []Parameter{
	{Name: "repository", Description: "the run's repository, owner/name, compared without case", Required: true},
}

// RunJobs is one of GitHub's workflow runs as the caller may see it (#519): its
// jobs, attempt by attempt, each as the list shows a job.
type RunJobs struct {
	Repository string `json:"repository"`
	Run        int64  `json:"run"`
	// Partial says the run held more jobs than one read answers, so its newest are
	// left out of every attempt.
	Partial  bool         `json:"partial"`
	Attempts []RunAttempt `json:"attempts"`
}

// RunAttempt is one attempt of a run, newest attempt first, its jobs oldest
// assignment first. Attempt zero is the jobs whose attempt GitHub's record has not
// given yet, which may be of more than one attempt. StartedAt is the earliest start
// of its jobs, empty while none started; RunMillis is from that to the latest of its
// results reaching billet, null while any of its jobs has no start or no result, so
// an attempt still running is never given a length.
type RunAttempt struct {
	Attempt   int64        `json:"attempt"`
	StartedAt string       `json:"started_at"`
	RunMillis *int64       `json:"run_ms"`
	Jobs      []JobSummary `json:"jobs"`
}

// runJobs answers one run's jobs the grant sees in the repository asked for, or
// 404 where it sees none: a run of a repository the caller may not see is one that
// does not exist.
func (a *API) runJobs(w http.ResponseWriter, r *http.Request, g *webauth.Grant, run string) {
	id, err := strconv.ParseInt(run, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != run {
		WriteError(w, http.StatusNotFound, CodeNotFound, "no run you may see has that number")

		return
	}
	repository, err := readRunQuery(r)
	if err != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, err.Error())

		return
	}

	rows, partial, err := a.jobs.RunJobs(r.Context(), id)
	if err != nil {
		WriteError(w, http.StatusServiceUnavailable, CodeUnavailable, "the run could not be read; try again")

		return
	}

	// THE CALLER'S AUTHORISATION FIRST, then the repository they asked for, row by row.
	scope := g.Scope()
	out := RunJobs{Repository: repository, Run: id, Partial: partial, Attempts: []RunAttempt{}}
	at := map[int64]int{}
	for i := range rows {
		row := &rows[i]
		if !scope.Sees(row.Repo) || !strings.EqualFold(row.Repo, repository) {
			continue
		}
		n, ok := at[row.RunAttempt]
		if !ok {
			n = len(out.Attempts)
			at[row.RunAttempt] = n
			out.Attempts = append(out.Attempts, RunAttempt{Attempt: row.RunAttempt, Jobs: []JobSummary{}})
		}
		out.Attempts[n].Jobs = append(out.Attempts[n].Jobs, summaryOf(row))
	}
	if len(out.Attempts) == 0 {
		WriteError(w, http.StatusNotFound, CodeNotFound, "no run you may see has that number")

		return
	}
	for i := range out.Attempts {
		out.Attempts[i].StartedAt, out.Attempts[i].RunMillis = attemptSpan(rows, out.Attempts[i])
	}
	// NEWEST ATTEMPT FIRST, the one not recorded last.
	slices.SortFunc(out.Attempts, func(x, y RunAttempt) int {
		switch {
		case x.Attempt == 0:
			return 1
		case y.Attempt == 0:
			return -1
		default:
			return int(y.Attempt - x.Attempt)
		}
	})

	WriteJSON(w, http.StatusOK, out)
}

// attemptSpan is an attempt's earliest start and its length, from the ledger's own
// times of the attempt's jobs, both by alloc's rules: a start is billet's record of
// it and an end GitHub's result reaching billet, as a job's run is counted.
func attemptSpan(rows []alloc.JobSummary, at RunAttempt) (string, *int64) {
	leases := map[string]bool{}
	for i := range at.Jobs {
		leases[at.Jobs[i].Lease] = true
	}
	var first, last alloc.JobSummary
	whole := true
	for i := range rows {
		row := &rows[i]
		if !leases[row.LeaseID] {
			continue
		}
		if row.StartedAt == "" || row.ResultAt == "" {
			whole = false
		}
		if row.StartedAt != "" && (first.StartedAt == "" || row.StartedAt < first.StartedAt) {
			first = *row
		}
		if row.ResultAt != "" && row.ResultAt > last.ResultAt {
			last = *row
		}
	}
	if !whole {
		return first.StartedAt, nil
	}
	span := alloc.JobSummary{StartedAt: first.StartedAt, ResultAt: last.ResultAt}

	return first.StartedAt, millis(span.Duration())
}

// readRunQuery reads a run request's repository, the one parameter it takes.
func readRunQuery(r *http.Request) (string, error) {
	v, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", errors.New("the query does not decode")
	}
	for k, vals := range v {
		if k != "repository" {
			return "", errors.New("a parameter a run does not take is given; it takes repository")
		}
		if len(vals) != 1 {
			return "", errors.New("a parameter is given more than once")
		}
	}
	s, ok := given(v, "repository")
	if !ok || !validRepository(s) {
		return "", errors.New("repository must be owner/name")
	}

	return s, nil
}
