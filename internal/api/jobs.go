package api

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/webauth"
)

// The list's bounds.
const (
	defaultPageSize = 50
	maxPageSize     = 200
	// scanBudget is how many rows one request reads looking for jobs the caller
	// may see; past it the page is returned short, with a cursor, rather than
	// read on without end for a caller who sees little of a busy deployment.
	scanBudget = 5000
	// scanPage is how many rows one read of the ledger takes.
	scanPage = 500
	// defaultWindow is how far back a list with no since reads.
	defaultWindow = 7 * 24 * time.Hour
)

var listParameters = []Parameter{
	{Name: "repository", Description: "only this repository, owner/name, compared without case"},
	{Name: "workflow", Description: "only this workflow, owner/name/path for every ref or with @ref for one; " +
		"its owner and name compared without case"},
	{Name: "tier", Description: "only this tier"},
	{Name: "state", Description: "only jobs in this state: waiting, running, finished or ended"},
	{Name: "result", Description: "only finished jobs with this result from GitHub, such as succeeded, failed or cancelled; " +
		"lowercase letters and underscores, at most 32"},
	{Name: "since", Description: "only jobs billet was assigned at or after this time; default seven days before until",
		Format: "date-time"},
	{Name: "until", Description: "only jobs billet was assigned before this time; default now", Format: "date-time"},
	{Name: "limit", Description: "at most this many jobs, 1 to 200; default 50", Format: "int32"},
	{Name: "cursor", Description: "where the previous page's next_cursor says to continue"},
}

// JobList is one page of the jobs the caller may see.
type JobList struct {
	Jobs []JobSummary `json:"jobs"`
	// NextCursor continues the list; empty when it is exhausted. A page shorter
	// than the limit with a cursor is one whose scan reached its budget before
	// it filled: there may be more.
	NextCursor string `json:"next_cursor"`
}

// JobSummary is one job as a list shows it. Every empty string and zero is
// "not recorded"; the times are the ledger's, RFC 3339 in UTC.
type JobSummary struct {
	Lease      string `json:"lease"`
	Tier       string `json:"tier"`
	Node       string `json:"node"`
	Repository string `json:"repository"`
	// WorkflowRef is owner/name/path@ref, as GitHub gave it.
	WorkflowRef string `json:"workflow_ref"`
	JobName     string `json:"job_name"`
	// RunID is the workflow run of the job that started; zero while none is known.
	RunID      int64 `json:"run_id"`
	RunAttempt int64 `json:"run_attempt"`
	// HeadSHA and HeadBranch are the commit and the branch GitHub records the run
	// at; empty until recorded.
	HeadSHA    string `json:"head_sha"`
	HeadBranch string `json:"head_branch"`
	// State is where the job is, in one of four words read from what the ledger
	// recorded of it: waiting (assigned to billet, not yet started), running
	// (started, with no result yet), finished (GitHub's result is recorded, in
	// result) or ended (its lease ended, in conclusion, and GitHub's result is not
	// recorded; a result that reaches billet later makes it finished).
	State JobState `json:"state"`
	// WaitMillis is the job's queue wait, from GitHub queueing it to its start, as
	// every billet report counts it; null until both are recorded. GitHub's clock
	// and billet's meet here, so it can be a little below zero.
	WaitMillis *int64 `json:"wait_ms"`
	// RunMillis is how long it ran, from its start to GitHub's result reaching
	// billet; null until both are recorded, and for two out of order.
	RunMillis *int64 `json:"run_ms"`
	Result    string `json:"result"`
	// Conclusion is how billet's lease for it ended: done, failed, or withdrawn, for a job
	// GitHub took back before a machine was started for it; empty while the lease is open.
	Conclusion string `json:"conclusion"`
	Disruption string `json:"disruption"`
	QueuedAt   string `json:"queued_at"`
	AssignedAt string `json:"assigned_at"`
	// StartedAt is when billet heard the job start. WaitMillis and RunMillis count from
	// GitHub's own time for it where billet has read GitHub's record of the job, which is
	// seconds earlier.
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at"`
	ResultAt   string `json:"result_at"`
	VCPU       int64  `json:"vcpu"`
	// MemoryBytes is the memory the job's lease was charged.
	MemoryBytes int64        `json:"memory_bytes"`
	Cache       CacheSummary `json:"cache"`
	// Usage is what the host measured, null when no report was recorded.
	Usage *UsageSummary `json:"usage"`
	// Energy is the job's energy and where it came from: its host's measurement, or
	// for a bought shape no host measured an estimate, said as one; null for
	// neither, which is not energy none.
	Energy *EnergyFigure `json:"energy"`
}

// EnergyFigure is one job's energy by one source: its active energy and the
// host's idle draw the source split off, zero for a source that splits none.
type EnergyFigure struct {
	Source            string `json:"source"`
	ActiveMicrojoules int64  `json:"active_uj"`
	IdleMicrojoules   int64  `json:"idle_uj"`
}

// CacheSummary is what each cache did for the job, as the node observed it; an
// empty token was not observed.
type CacheSummary struct {
	Image   string `json:"image"`
	Actions string `json:"actions"`
	Sticky  string `json:"sticky"`
	Git     string `json:"git"`
	Bazel   string `json:"bazel"`
	Go      string `json:"go"`
	Npm     string `json:"npm"`
}

// UsageSummary is the part of a job's usage report a list shows. Unmeasured
// names the groups the host could not read, whose figures are not zeros.
type UsageSummary struct {
	Unmeasured      []string `json:"unmeasured"`
	WindowMillis    int64    `json:"window_ms"`
	CPUUserMicros   int64    `json:"cpu_user_us"`
	CPUSystemMicros int64    `json:"cpu_system_us"`
	MemoryPeakBytes int64    `json:"memory_peak_bytes"`
}

// listQuery is a list request, read and checked.
type listQuery struct {
	filter     alloc.JobFilter
	repository string
	// workflow is the workflow without its ref, and ref its @ref, empty for
	// every ref.
	workflow, ref string
	// state is the state asked for and result GitHub's result, each empty for any.
	state, result string
	// bound is what a cursor is sealed to: every narrowing and the window as given, so
	// a cursor carried to other filters is refused rather than skipping what they match.
	bound string
	limit int
	after alloc.JobCursor
}

// cursorJSON is a cursor's content: where the scan stopped.
type cursorJSON struct {
	QueuedAt string `json:"q"`
	Lease    string `json:"l"`
}

// listJobs answers one page of the jobs the grant sees, newest first.
func (a *API) listJobs(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	q, err := a.readListQuery(r)
	if err != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, err.Error())

		return
	}

	out := JobList{Jobs: []JobSummary{}}
	admit := a.admitJobs(g)
	after := q.after
	scanned := 0

	for {
		rows, err := a.jobs.List(r.Context(), q.filter, after, scanPage)
		if err != nil {
			WriteError(w, http.StatusServiceUnavailable, CodeUnavailable, "the jobs could not be read; try again")

			return
		}

		for i := range rows {
			row := &rows[i]
			scanned++
			after = row.Cursor()

			// THE CALLER'S AUTHORISATION FIRST, then their narrowing: a row they may
			// not see is skipped whatever they asked for.
			if admit(row.Admission) && q.matches(row) {
				out.Jobs = append(out.Jobs, summaryOf(row))
			}

			if len(out.Jobs) == q.limit || scanned == scanBudget {
				out.NextCursor = a.encodeCursor(after, q.bound)
				if i == len(rows)-1 && len(rows) < scanPage {
					out.NextCursor = ""
				}
				WriteJSON(w, http.StatusOK, out)

				return
			}
		}

		if len(rows) < scanPage {
			WriteJSON(w, http.StatusOK, out)

			return
		}
	}
}

// matches says a row is in the repository, workflow, state and result the
// caller asked for, names compared as GitHub compares them: the owner and name
// without case, a workflow's path and ref exactly. A state is the one the list
// words a row with (jobState), a result GitHub's word exactly.
func (q *listQuery) matches(row *alloc.JobSummary) bool {
	if q.repository != "" && !strings.EqualFold(row.Repo, q.repository) {
		return false
	}
	if q.state != "" && jobState(row) != JobState(q.state) {
		return false
	}
	if q.result != "" && row.Result != q.result {
		return false
	}
	if q.workflow == "" {
		return true
	}

	workflow, ref, _ := strings.Cut(row.WorkflowRef, "@")
	if !sameWorkflow(workflow, q.workflow) {
		return false
	}

	return q.ref == "" || ref == q.ref
}

// sameWorkflow compares owner/name/path, the owner and name without case.
func sameWorkflow(a, b string) bool {
	ao, an, ap, okA := splitWorkflow(a)
	bo, bn, bp, okB := splitWorkflow(b)

	return okA && okB && strings.EqualFold(ao, bo) && strings.EqualFold(an, bn) && ap == bp
}

func splitWorkflow(w string) (string, string, string, bool) {
	parts := strings.SplitN(w, "/", 3)
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", "", false
	}

	return parts[0], parts[1], parts[2], true
}

// readListQuery reads a list request. A parameter given at all and not
// understood is refused, never read as none.
func (a *API) readListQuery(r *http.Request) (listQuery, error) {
	// A QUERY THAT DOES NOT DECODE IS REFUSED: read leniently, a narrowing it could not decode
	// would be dropped, and the list answered broader than asked.
	v, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return listQuery{}, errors.New("the query does not decode")
	}
	for k, vals := range v {
		if len(vals) != 1 {
			return listQuery{}, errors.New("a parameter is given more than once")
		}
		if !knownListParameter(k) {
			return listQuery{}, errors.New("a parameter this list does not take is given; it takes repository, workflow, tier, state, result, since, until, limit and cursor")
		}
	}

	q := listQuery{limit: defaultPageSize}

	if s, ok := given(v, "repository"); ok {
		if !validRepository(s) {
			return listQuery{}, errors.New("repository must be owner/name")
		}
		q.repository = s
	}
	if s, ok := given(v, "workflow"); ok {
		workflow, ref, hasRef := strings.Cut(s, "@")
		if _, _, _, ok := splitWorkflow(workflow); !ok || (hasRef && ref == "") {
			return listQuery{}, errors.New("workflow must be owner/name/path, or owner/name/path@ref")
		}
		q.workflow, q.ref = workflow, ref
	}
	if s, ok := given(v, "tier"); ok {
		q.filter.Tier = s
	}
	if s, ok := given(v, "state"); ok {
		if js := JobState(s); js != JobWaiting && js != JobRunning && js != JobFinished && js != JobEnded {
			return listQuery{}, errors.New("state must be waiting, running, finished or ended")
		}
		q.state = s
	}
	if s, ok := given(v, "result"); ok {
		if !resultWord(s) {
			return listQuery{}, errors.New("result must be lowercase letters and underscores, at most 32")
		}
		// A RESULT IS A FINISHED JOB'S: asked beside another state, it matches nothing, so it is refused.
		if q.state != "" && JobState(q.state) != JobFinished {
			return listQuery{}, errors.New("result is only a finished job's, so state must be finished or not given")
		}
		q.result = s
	}

	until := a.now().UTC()
	if s, ok := given(v, "until"); ok {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return listQuery{}, errors.New("until must be an RFC 3339 time")
		}
		until = t
	}
	since := until.Add(-defaultWindow)
	if s, ok := given(v, "since"); ok {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return listQuery{}, errors.New("since must be an RFC 3339 time")
		}
		since = t
	}
	if !until.After(since) {
		return listQuery{}, errors.New("until must be after since")
	}
	q.filter.Since, q.filter.Until = since, until

	if s, ok := given(v, "limit"); ok {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > maxPageSize {
			return listQuery{}, errors.New("limit must be a number from 1 to 200")
		}
		q.limit = n
	}

	_, sinceGiven := given(v, "since")
	_, untilGiven := given(v, "until")
	q.bound = q.binding(sinceGiven, untilGiven)

	if s, ok := given(v, "cursor"); ok {
		c, err := a.decodeCursor(s, q.bound)
		if err != nil {
			return listQuery{}, err
		}
		q.after = c
	}

	return q, nil
}

// given is a parameter's value and whether it was given at all, even empty.
func given(v map[string][]string, k string) (string, bool) {
	vals, ok := v[k]
	if !ok {
		return "", false
	}

	return vals[0], true
}

func knownListParameter(k string) bool {
	for _, p := range listParameters {
		if p.Name == k {
			return true
		}
	}

	return false
}

// binding is what a cursor is sealed to: every narrowing as matches compares it
// (the repository and a workflow's owner and name folded as EqualFold folds them,
// a workflow's path and ref, the tier, state and result exactly) and each end of
// the window as the instant it names, or that it was not given, each field
// prefixed by its length, so no two narrowings that match differently bind alike
// and no two that match alike bind differently.
func (q *listQuery) binding(sinceGiven, untilGiven bool) string {
	workflow := ""
	if owner, name, path, ok := splitWorkflow(q.workflow); ok {
		workflow = folded(owner) + "/" + folded(name) + "/" + path
	}
	instant := func(given bool, t time.Time) string {
		if !given {
			return "-"
		}

		return t.UTC().Format(time.RFC3339Nano)
	}
	var b strings.Builder
	for _, f := range []string{folded(q.repository), workflow, q.ref, q.filter.Tier, q.state, q.result,
		instant(sinceGiven, q.filter.Since), instant(untilGiven, q.filter.Until)} {
		fmt.Fprintf(&b, "%d:%s;", len(f), f)
	}

	return b.String()
}

// folded is s with each rune the least of those strings.EqualFold takes it for,
// so two strings EqualFold matches are folded alike, and only those.
func folded(s string) string {
	var b strings.Builder
	for _, r := range s {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		b.WriteRune(least)
	}

	return b.String()
}

// resultWord says s is a word GitHub's results are written in: lowercase
// letters and underscores, 1 to 32 of them.
func resultWord(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && c != '_' {
			return false
		}
	}

	return true
}

// validRepository says s is owner/name.
func validRepository(s string) bool {
	owner, name, ok := strings.Cut(s, "/")

	return ok && owner != "" && name != "" && !strings.Contains(name, "/")
}

// errBadCursor is a cursor this list did not hand out, or handed out before the
// control plane last started.
var errBadCursor = errors.New("cursor is not one this list handed out for these filters; start the list again")

// encodeCursor is a cursor as the list hands it out: sealed under this
// process's key. SEALED, NOT SIGNED: a page whose scan ran out of budget names
// the last row it read, which can be a job of a repository the caller may not
// see, and its lease and time are not theirs to read. A cursor from before a
// restart is refused, and the list is begun again.
//
// IT IS SEALED TO BOUND, the request's narrowing, as additional data: it is opened
// only beside the same narrowing.
func (a *API) encodeCursor(c alloc.JobCursor, bound string) string {
	body, err := json.Marshal(cursorJSON{QueuedAt: c.QueuedAt, Lease: c.LeaseID})
	if err != nil {
		return ""
	}

	nonce := make([]byte, a.cursors.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}

	return base64.RawURLEncoding.EncodeToString(a.cursors.Seal(nonce, nonce, body, []byte(bound)))
}

func (a *API) decodeCursor(s, bound string) (alloc.JobCursor, error) {
	sealed, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(sealed) > 512 || len(sealed) < a.cursors.NonceSize() {
		return alloc.JobCursor{}, errBadCursor
	}

	n := a.cursors.NonceSize()
	body, err := a.cursors.Open(nil, sealed[:n], sealed[n:], []byte(bound))
	if err != nil {
		return alloc.JobCursor{}, errBadCursor
	}

	var c cursorJSON
	if err := json.Unmarshal(body, &c); err != nil || c.QueuedAt == "" || c.Lease == "" {
		return alloc.JobCursor{}, errBadCursor
	}

	return alloc.JobCursor{QueuedAt: c.QueuedAt, LeaseID: c.Lease}, nil
}

// JobState is where a job is, read from what the ledger recorded of it.
type JobState string

// The words a job's state is said in.
const (
	JobWaiting  JobState = "waiting"
	JobRunning  JobState = "running"
	JobFinished JobState = "finished"
	JobEnded    JobState = "ended"
)

// jobState is where a job is, from what the ledger recorded: GitHub's result
// first, since a job GitHub finished is finished whatever its lease did after,
// then the lease's end, then its start.
func jobState(r *alloc.JobSummary) JobState {
	return jobStateOf(r.Result, r.Conclusion != "", r.StartedAt != "")
}

// jobStateOf is the one rule a job's state is worded by, from GitHub's result, whether its
// lease's end is recorded, and whether its start is.
func jobStateOf(result string, concluded, started bool) JobState {
	switch {
	case result != "":
		return JobFinished
	case concluded:
		return JobEnded
	case started:
		return JobRunning
	default:
		return JobWaiting
	}
}

// millis is a duration in milliseconds, or nil when it was not measured.
func millis(d time.Duration, ok bool) *int64 {
	if !ok {
		return nil
	}
	ms := d.Milliseconds()

	return &ms
}

func summaryOf(r *alloc.JobSummary) JobSummary {
	s := JobSummary{Lease: r.LeaseID, Tier: r.Tier, Node: r.Node, Repository: r.Repo, WorkflowRef: r.WorkflowRef,
		JobName: r.JobName, RunID: r.GitHubRunID, RunAttempt: r.RunAttempt, HeadSHA: r.HeadSHA,
		HeadBranch: r.HeadBranch, State: jobState(r),
		WaitMillis: millis(r.Wait()), RunMillis: millis(r.Duration()), Result: r.Result,
		Conclusion: r.Conclusion, Disruption: r.Disruption, QueuedAt: r.QueuedAt, AssignedAt: r.AssignedAt,
		StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, ResultAt: r.ResultAt, VCPU: r.VCPU, MemoryBytes: r.Memory,
		Cache: CacheSummary{Image: string(r.Caches.ImageCache), Actions: string(r.Caches.ActionsCache),
			Sticky: string(r.Caches.Sticky), Git: string(r.Caches.Git), Bazel: string(r.Caches.Bazel),
			Go: string(r.Caches.Go), Npm: string(r.Caches.Npm)}}
	if u := r.Usage; u != nil {
		unmeasured := u.Unmeasured
		if unmeasured == nil {
			unmeasured = []string{}
		}
		s.Usage = &UsageSummary{Unmeasured: unmeasured, WindowMillis: u.WindowMillis,
			CPUUserMicros: u.CPUUserMicros, CPUSystemMicros: u.CPUSystemMicros, MemoryPeakBytes: u.MemoryPeakBytes}
	}
	switch d, ran := r.Duration(); {
	case r.Usage != nil && r.Usage.Measured(alloc.UsageEnergy):
		s.Energy = &EnergyFigure{Source: r.Usage.EnergySource, ActiveMicrojoules: r.Usage.EnergyActiveMicrojoules,
			IdleMicrojoules: r.Usage.EnergyIdleMicrojoules}
	default:
		if e, ok := jobrecord.EnergyEstimate(r.InstanceType, r.Usage, r.VCPU, d, ran); ok {
			s.Energy = &EnergyFigure{Source: energyEstimate, ActiveMicrojoules: e.Microjoules}
		}
	}

	return s
}

// job answers one job's record, authorised on the job's own repository. A lease
// the caller may not see is answered as one that does not exist, so a list of
// leases cannot be probed for another repository's jobs; one that could not be
// read is could-not-tell.
func (a *API) job(w http.ResponseWriter, r *http.Request, g *webauth.Grant, lease string) {
	if !validLease(lease) {
		WriteError(w, http.StatusNotFound, CodeNotFound, "no job you may see has that lease")

		return
	}

	// AUTHORISED ON THE JOB'S OWN ROW, BEFORE ANYTHING ELSE OF IT IS READ: a job
	// the caller may not see answers exactly as one that does not exist, whatever
	// reading the rest of it would have met.
	one := a.admitOneJob(g)
	rec, err := a.jobs.Record(r.Context(), lease, one.Admit)
	switch {
	case errors.Is(err, alloc.ErrLeaseNotFound):
		WriteError(w, http.StatusNotFound, CodeNotFound, "no job you may see has that lease")

		return
	case errors.Is(err, jobrecord.ErrNotAdmitted):
		refuseJob(w, one)

		return
	case err != nil && afterRead(r.Context(), g, a.now()) == refuseGrantEnded:
		// A READ ITS GRANT'S END CANCELLED is of a job that no longer exists to the caller.
		WriteError(w, http.StatusNotFound, CodeNotFound, "no job you may see has that lease")

		return
	case err != nil:
		WriteError(w, http.StatusServiceUnavailable, CodeUnavailable, "the job could not be read; try again")

		return
	case !one.Admit(rec.Admission):
		refuseJob(w, one)

		return
	}

	body, err := rec.ForRepositoryReader()
	if err != nil {
		WriteError(w, http.StatusInternalServerError, CodeUnavailable, "the job's record could not be encoded")

		return
	}
	// AUTHORISED ONCE MORE, ENCODED AND BEFORE A BYTE IS WRITTEN: a grant narrowed or ended while the
	// record was read releases none of it.
	if !a.mayStillAnswerJob(w, r, g, lease, rec.Admission) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	WriteBody(w, append(body, '\n'))
}

// validLease says s is a lease id as billet mints them: 32 lower-case hex
// digits. Anything else names no lease, and is not read.
func validLease(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}
