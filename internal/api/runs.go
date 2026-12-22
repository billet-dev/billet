package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/webauth"
)

var runParameters = []Parameter{
	{Name: "repository", Description: "the run's repository, owner/name, compared without case", Required: true},
}

// The run's bounds: at most maxRunJobs of its jobs the caller may see are shown,
// and a read scans at most runScan of its rows, every repository's, for them.
const (
	maxRunJobs = 1000
	runScan    = 2*maxRunJobs + 1
)

// RunJobs is one of GitHub's workflow runs as the caller may see it (#519): the
// jobs that started in it, attempt by attempt, each as the list shows a job.
type RunJobs struct {
	Repository string `json:"repository"`
	Run        int64  `json:"run"`
	// Partial says the caller may see more of the run's jobs than one answer holds,
	// or a read could not tell, so its newest are left out, every count is at least
	// what it says, and no attempt is given a length.
	Partial  bool         `json:"partial"`
	Attempts []RunAttempt `json:"attempts"`
}

// RunAttempt is one attempt of a run, newest attempt first, its jobs oldest
// assignment first. Attempt zero is the jobs whose attempt GitHub's record has not
// given yet, which may be of more than one attempt. StartedAt is the earliest time
// billet heard one of its jobs start, empty while none started; RunMillis is from the first
// of them to begin, by GitHub's own time where billet has read it, which is seconds
// earlier, to the latest of its results reaching billet, null while any of its jobs has no run by the list's rule
// (a start and a result, in order) or the run is partial, so an attempt still
// running, or one some of whose jobs are not shown, is never given a length.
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

	// A REPOSITORY THE CALLER MAY NOT SEE holds no run they may see, whatever the ledger would say.
	if !g.Scope().Sees(repository) {
		WriteError(w, http.StatusNotFound, CodeNotFound, "no run you may see has that number")

		return
	}

	rows, err := a.jobs.RunJobs(r.Context(), id, runScan)

	// WHAT THE GRANT SEES NOW, AFTER THE READ AND BEFORE ITS ERROR: a grant narrowed or revoked
	// while it ran has ended (and the read with it), and a repository it no longer sees is one whose
	// run it may not be shown, which is 404 whatever became of the read; a request that only ran
	// out of time is could-not-tell.
	one := a.admitOneJob(g)
	// THE REPOSITORY ASKED FOR BY GITHUB'S ID TOO, where the grant holds one, so a run recorded under
	// the name the repository had before a rename is its run (#519).
	askedID, _ := g.Scope().RepositoryIDFor(repository)
	if !a.mayStillAnswerRun(w, r, g, repository) {
		return
	}
	if err != nil {
		WriteError(w, http.StatusServiceUnavailable, CodeUnavailable, "the run could not be read; try again")

		return
	}

	// THE CALLER'S AUTHORISATION FIRST, by GitHub's ids proved for each row's run (#519), then the
	// repository they asked for, row by row; THE BOUND ON WHAT THEY MAY SEE, and a scan that stopped
	// at its own bound could-not-tell, so partial.
	admitted := make([]alloc.JobSummary, 0, min(len(rows), maxRunJobs+1))
	for i := range rows {
		// A NAME NO REPOSITORY OF GITHUB'S HAS (outside printable ASCII, which Go's folding would
		// match otherwise than GitHub's) is admitted to nobody.
		// BY ID WHERE BOTH ARE KNOWN, the name only where one is not: a proved row of another
		// repository that once held the name is not the asked repository's run.
		named := strings.EqualFold(rows[i].Repo, repository)
		if rowID := rows[i].Admission.IDs.RepositoryID; askedID > 0 && rowID > 0 {
			named = rowID == askedID
		}
		if asciiName(rows[i].Repo) && named && one.Admit(rows[i].Admission) {
			admitted = append(admitted, rows[i])
		}
	}
	// A RUN OF NONE OF THEIRS IS NONE, however many rows of others' the scan met: a run wholly of
	// another repository answers as one that does not exist.
	partial := len(admitted) > maxRunJobs || len(rows) == runScan
	admitted = admitted[:min(len(admitted), maxRunJobs)]
	if len(admitted) == 0 {
		// A RUN OF A REPOSITORY IT COULD NOT TELL OF, or a row of it it could not, is could-not-tell.
		if (one.couldNotTell.Load() || g.Scope().Unresolved(repository)) && g.HoldsAt(a.now()) {
			WriteError(w, http.StatusServiceUnavailable, CodeUnavailable,
				"whether you may see the run could not be told; try again")

			return
		}
		WriteError(w, http.StatusNotFound, CodeNotFound, "no run you may see has that number")

		return
	}

	out := RunJobs{Repository: repository, Run: id, Partial: partial, Attempts: []RunAttempt{}}
	at := map[int64]int{}
	for i := range admitted {
		row := &admitted[i]
		n, ok := at[row.RunAttempt]
		if !ok {
			n = len(out.Attempts)
			at[row.RunAttempt] = n
			out.Attempts = append(out.Attempts, RunAttempt{Attempt: row.RunAttempt, Jobs: []JobSummary{}})
		}
		out.Attempts[n].Jobs = append(out.Attempts[n].Jobs, summaryOf(row))
	}
	for i := range out.Attempts {
		out.Attempts[i].StartedAt, out.Attempts[i].RunMillis = attemptSpan(admitted, out.Attempts[i])
		if partial {
			out.Attempts[i].RunMillis = nil
		}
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

	// ENCODED, THEN AUTHORISED ONCE MORE, then written: a grant or a deadline that ended while up to a
	// thousand jobs were grouped and encoded releases none of them.
	body, err := json.Marshal(out)
	if err != nil {
		WriteError(w, http.StatusInternalServerError, CodeUnavailable, "the run could not be encoded")

		return
	}
	if !a.mayStillAnswerRun(w, r, g, repository) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	WriteBody(w, append(body, '\n'))
}

// mayStillAnswerRun says the request may still be answered with the run, or answers it: 404
// where the grant ended or no longer sees the repository (authority lost, the run then one that
// does not exist to them), 503 where the request alone ran out of time.
func (a *API) mayStillAnswerRun(w http.ResponseWriter, r *http.Request, g *webauth.Grant, repository string) bool {
	refusal := afterRead(r.Context(), g, a.now())
	switch {
	case refusal == refuseGrantEnded || !g.Scope().Sees(repository):
		WriteError(w, http.StatusNotFound, CodeNotFound, "no run you may see has that number")

		return false
	case refusal != nil:
		WriteError(w, http.StatusServiceUnavailable, CodeUnavailable, "the run could not be read in time; try again")

		return false
	}

	return true
}

// attemptSpan is an attempt's earliest start, as billet recorded it, and its length, from
// the first of its jobs to begin to the last result to reach billet, each by the rule a
// job's run is counted by. The two starts can be different jobs', since GitHub's messages
// of them can arrive in another order than they began.
func attemptSpan(rows []alloc.JobSummary, at RunAttempt) (string, *int64) {
	leases := map[string]bool{}
	for i := range at.Jobs {
		leases[at.Jobs[i].Lease] = true
	}
	var first, last alloc.JobSummary
	var began time.Time
	whole := true
	for i := range rows {
		row := &rows[i]
		if !leases[row.LeaseID] {
			continue
		}
		// EACH JOB'S OWN RUN BY THE LIST'S RULE, so one job's reversed times are not hidden by another's.
		if _, ok := row.Duration(); !ok {
			whole = false
		}
		if row.StartedAt != "" && (first.StartedAt == "" || row.StartedAt < first.StartedAt) {
			first = *row
		}
		if at := row.Began(); !at.IsZero() && (began.IsZero() || at.Before(began)) {
			began = at
		}
		if row.ResultAt != "" && row.ResultAt > last.ResultAt {
			last = *row
		}
	}
	if !whole {
		return first.StartedAt, nil
	}
	span := alloc.JobSummary{StartedAt: began.Format(time.RFC3339Nano), ResultAt: last.ResultAt}

	return first.StartedAt, millis(span.Duration())
}

// asciiName says s is printable ASCII, as every name GitHub gives a repository is, so the
// ledger's LOWER and Go's ToLower fold it alike.
func asciiName(s string) bool {
	for i := range len(s) {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}

	return true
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
	if !ok || !validRepository(s) || !asciiName(s) {
		return "", errors.New("repository must be owner/name, as GitHub names it")
	}

	return s, nil
}
