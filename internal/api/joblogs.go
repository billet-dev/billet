package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/webauth"
)

// LogNotice is said wherever a line a job wrote is answered (ADR-031).
const LogNotice = "What the job wrote to its log. A job can write anything there; billet does not act on it."

// The logs' bounds: the most lines one read asks a node for (nodeapi.MaxLogReadLines); how
// many reads one person makes a minute; how many reads ask nodes at once, how many of those
// one person holds, and how long a read waits for a place; how many reads of the index run at
// once; and how long a node is waited for.
const (
	MaxLogLines       = 2048
	logsPerMinute     = 120
	logsAskedAtOnce   = 8
	logsAskedOfPerson = 2
	logsPlaceWait     = 5 * time.Second
	logsIndexAtOnce   = 4
	logLinesReadWait  = 30 * time.Second
)

// ErrLogNodeAway says the node that ran a job is not connected to be asked for its lines:
// could-not-tell, never lines that do not exist.
var ErrLogNodeAway = errors.New("api: the node that ran the job cannot be asked now")

// JobLogs is where the API reads a job's log: its steps from the control plane's index, and
// its lines from the node that ran it (ADR-031). Each reads the job's own row and admits it on
// its repository before anything of its log is read: jobrecord.ErrNotAdmitted for one admit
// refuses, alloc.ErrLeaseNotFound for a lease never assigned a job, and any other error
// could-not-tell.
type JobLogs interface {
	// Admit reads the job's row and admits it, reading nothing of its log: what a read of its
	// lines asks before it takes a place among those that ask nodes.
	Admit(ctx context.Context, lease string, admit func(alloc.JobRepository) bool) error
	// Chunks is the job's chunks as the index holds them, in line order, and whether the
	// index's bound cut them short.
	Chunks(ctx context.Context, lease string, admit func(alloc.JobRepository) bool) ([]LogChunk, bool, error)
	// Lines is the job's lines from first to last, inclusive, as its node holds them, each
	// line once and in order; ErrLogNodeAway for a node not connected.
	Lines(ctx context.Context, lease string, admit func(alloc.JobRepository) bool, first, last int64) (JobLogLines, error)
	// LinesAt is the job's lines numbered lines, each at most once and in order, as its node
	// holds them, in one read of the node, with the errors Lines answers.
	LinesAt(ctx context.Context, lease string, admit func(alloc.JobRepository) bool, lines []int64) (JobLogLines, error)
	// CheckQuery says whether the index can search a person's query: ErrLogQuery, wrapped
	// with why, where it cannot. It reads nothing.
	CheckQuery(query string) error
	// Search searches the index for spec's query in spec's leases' rows alone, newest first,
	// within a bound and a budget of its own, which it says cut it: ErrLogQuery, wrapped with
	// why, for a query the index cannot search, ErrLogIndexAbsent for no index, and any other
	// error could-not-tell. Leases are the caller's to have admitted.
	Search(ctx context.Context, spec LogSearchSpec) (LogSearchFound, error)
}

// LogChunk is one chunk of a job's log as the index holds it.
type LogChunk struct {
	FirstLine, Lines, Step int64
	StepName               string
}

// JobLog is a job's log as the control plane's index holds it: its steps, each with the
// ranges of its lines, whose text is read from the node that ran the job.
type JobLog struct {
	Notice string       `json:"notice"`
	Steps  []JobLogStep `json:"steps"`
	// Cut says the job's log holds more chunks than one answer names, so its last steps
	// are left out or end early.
	Cut bool `json:"cut"`
	// Incomplete says the index misses the job's first lines, or lines between two it holds:
	// its days are removed past their age and size, oldest first, and a job's chunks can span
	// more than one. Lines after the last it holds are not told apart from lines not written
	// or not shipped yet, so false is never a promise that the log is whole.
	Incomplete bool `json:"incomplete"`
}

// JobLogStep is one step's lines, numbered from 0 across the job, in the ranges its chunks
// hold. Name is the step's name as the runner's own log gave it, which the job could have
// written; empty for the runner's setup and cleanup.
type JobLogStep struct {
	Step      int64      `json:"step"`
	Name      string     `json:"name"`
	FirstLine int64      `json:"first_line"`
	LastLine  int64      `json:"last_line"`
	Lines     int64      `json:"lines"`
	Ranges    []LogRange `json:"ranges"`
}

// LogRange is an inclusive range of a job's line numbers.
type LogRange struct {
	First int64 `json:"first"`
	Last  int64 `json:"last"`
}

// JobLogLines is some of a job's lines as the node that ran it holds them. Held false is a
// node that no longer keeps this job's log, which is never lines that do not exist; Cut says
// a bound stopped the read before the last line asked for; Unreadable counts the chunks the
// node could not read back.
type JobLogLines struct {
	Notice     string       `json:"notice"`
	Held       bool         `json:"held"`
	Cut        bool         `json:"cut"`
	Unreadable int          `json:"unreadable"`
	Lines      []JobLogLine `json:"lines"`
}

// JobLogLine is one line: WHAT THE JOB WROTE, with when the runner stamped it on the guest's
// clock, null where it carried no stamp.
type JobLogLine struct {
	Line     int64  `json:"line"`
	AtMillis *int64 `json:"at_ms"`
	Text     string `json:"text"`
}

var logLinesParameters = []Parameter{
	{Name: "first", Description: "the first line, counted from 0 across the job", Format: "int64", Required: true},
	{Name: "last", Description: "the last line, inclusive; at most 2,048 lines from first", Format: "int64",
		Required: true},
}

var (
	refuseLogsNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane keeps no job's log"}
	refuseLogsTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"too many reads of jobs' logs just now; try again in a minute"}
	refuseLogsUnreadable = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the job's log could not be read; try again"}
	refuseLogNodeAway = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the node that ran this job cannot be asked for its log now; try again"}
	refuseLogsBusy = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"other reads of jobs' logs are under way just now; try again"}
	refuseLogsOwnShare = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"you have two reads of jobs' logs under way; try again when one has ended"}
)

// pool is some reads of the logs that run at once, and how many of them each person holds:
// at most ofPerson, past which own is the refusal, and busy when none came free in time.
type pool struct {
	places    chan struct{}
	ofPerson  int
	own, busy *Refusal

	mu   sync.Mutex
	held map[string]int
}

func newPool(n, ofPerson int, own, busy *Refusal) *pool {
	return &pool{places: make(chan struct{}, n), ofPerson: ofPerson, own: own, busy: busy, held: map[string]int{}}
}

// jobLogs bounds what is asked of the logs: a person's reads a minute; the reads asking nodes
// at once, and how many of those each person holds; the reads of the index at once; and the
// searches across jobs, a person's a minute and at once, apart from every other read.
type jobLogs struct {
	logs      JobLogs
	people    perPerson
	asking    *pool
	reading   *pool
	searches  perPerson
	searching *pool
}

func newJobLogs(l JobLogs, now func() time.Time) *jobLogs {
	return &jobLogs{logs: l, people: perPerson{now: now, span: time.Minute, limit: logsPerMinute},
		asking:    newPool(logsAskedAtOnce, logsAskedOfPerson, refuseLogsOwnShare, refuseLogsBusy),
		reading:   newPool(logsIndexAtOnce, logsAskedOfPerson, refuseLogsOwnShare, refuseLogsBusy),
		searches:  perPerson{now: now, span: time.Minute, limit: logSearchPerMinute},
		searching: newPool(logSearchAtOnce, logSearchOfPerson, refuseLogSearchOwnShare, refuseLogSearchBusy)}
}

// WithJobLogs reads jobs' logs from l (#534, ADR-031).
func WithJobLogs(l JobLogs) Option {
	return func(a *API) { a.logs = newJobLogs(l, a.now) }
}

// take takes one of p's places for person, waiting at most logsPlaceWait for it, and at most
// ofPerson of them for one person; release gives it back. A nil release is no place,
// with the refusal that says why: the person holds their share, or none came free in time,
// or ctx ended (nil, for a caller that has gone).
func (p *pool) take(ctx context.Context, person string) (func(), *Refusal) {
	p.mu.Lock()
	if p.held[person] >= p.ofPerson {
		p.mu.Unlock()

		return nil, p.own
	}
	p.held[person]++
	p.mu.Unlock()

	unhold := func() {
		p.mu.Lock()
		defer p.mu.Unlock()

		p.held[person]--
		if p.held[person] <= 0 {
			delete(p.held, person)
		}
	}

	timer := time.NewTimer(logsPlaceWait)
	defer timer.Stop()

	select {
	case p.places <- struct{}{}:
		return func() { <-p.places; unhold() }, nil
	case <-timer.C:
		unhold()

		return nil, p.busy
	case <-ctx.Done():
		unhold()

		return nil, nil
	}
}

// logsAdmit is the logs' first asks after the request's parameters: the lease a lease, and
// the person within their reads a minute. A refusal is written and false answered.
func (a *API) logsAdmit(w http.ResponseWriter, g *webauth.Grant, lease string) bool {
	switch {
	case !validLease(lease):
		WriteError(w, http.StatusNotFound, CodeNotFound, "no job you may see has that lease")

		return false
	case !a.logs.people.take(personKey(g)):
		a.writeRefusal(w, refuseLogsTooMany)

		return false
	}

	return true
}

// logRefusal writes what a read of a job's log met: a job the caller may not see answers as
// one that does not exist, whatever reading its log would have met.
func (a *API) logRefusal(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, alloc.ErrLeaseNotFound), errors.Is(err, jobrecord.ErrNotAdmitted):
		WriteError(w, http.StatusNotFound, CodeNotFound, "no job you may see has that lease")
	case errors.Is(err, ErrLogNodeAway):
		a.writeRefusal(w, refuseLogNodeAway)
	default:
		a.writeRefusal(w, refuseLogsUnreadable)
	}
}

// logRefusalOf is logRefusal for a read one admitted: a job it refused that it could not tell of is
// could-not-tell.
func (a *API) logRefusalOf(w http.ResponseWriter, one *oneJob, err error) {
	if errors.Is(err, jobrecord.ErrNotAdmitted) {
		refuseJob(w, one)

		return
	}
	a.logRefusal(w, err)
}

// writeLogOnceAdmitted encodes v, then admits the job again by its row as it is now, and only then writes
// it: a job admitted by its name may have been proved, while its log was read or encoded, to a repository
// the caller does not see.
func (a *API) writeLogOnceAdmitted(w http.ResponseWriter, r *http.Request, g *webauth.Grant, lease string, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		WriteError(w, http.StatusInternalServerError, CodeUnavailable, "the job's log could not be encoded")

		return
	}
	if !a.mayStillAnswerJob(w, r, g, lease, alloc.JobRepository{}) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	WriteBody(w, append(body, '\n'))
}

// jobLog answers a job's steps, authorised on the job's own repository first.
func (a *API) jobLog(w http.ResponseWriter, r *http.Request, g *webauth.Grant, lease string) {
	if a.logs == nil {
		a.writeRefusal(w, refuseLogsNotOffered)

		return
	}
	if len(r.URL.Query()) != 0 {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "a job's log takes no parameter")

		return
	}
	if !a.logsAdmit(w, g, lease) {
		return
	}

	// ADMITTED BEFORE IT WAITS FOR A PLACE: a job the caller may not see takes nobody's.
	one := a.admitOneJob(g)
	if err := a.logs.logs.Admit(r.Context(), lease, one.Admit); err != nil {
		a.logRefusalOf(w, one, err)

		return
	}

	release, refusal := a.logs.reading.take(r.Context(), personKey(g))
	if release == nil {
		if refusal != nil {
			a.writeRefusal(w, refusal)
		}

		return
	}
	defer release()

	// ADMITTED AFRESH ONCE IT HAS A PLACE: the grant and the job's row may each have moved while it waited.
	one = a.admitOneJob(g)
	chunks, cut, err := a.logs.logs.Chunks(r.Context(), lease, one.Admit)
	if err != nil {
		a.logRefusalOf(w, one, err)

		return
	}

	steps, incomplete := stepsOf(chunks)
	a.writeLogOnceAdmitted(w, r, g, lease, JobLog{Notice: LogNotice, Steps: steps, Cut: cut, Incomplete: incomplete})
}

// stepsOf is a job's steps from its chunks, which are in line order: each step's ranges of
// lines (chunks that run on merged into one), its first and last line and how many it holds,
// in the order of their first lines, named by the first chunk that gave a name; and whether
// the chunks leave a line out before the last of them, which a day removed from the index
// does.
func stepsOf(chunks []LogChunk) ([]JobLogStep, bool) {
	byStep := map[int64]*JobLogStep{}
	incomplete := len(chunks) > 0 && chunks[0].FirstLine > 0
	var next int64

	for i, c := range chunks {
		if i > 0 && c.FirstLine > next {
			incomplete = true
		}

		// A CHUNK OVERLAPPING ONE BEFORE IT counts only the lines no chunk before it held: a
		// node that numbered a lease again would otherwise count them twice.
		if i > 0 && c.FirstLine < next {
			if c.FirstLine+c.Lines <= next {
				continue
			}
			c.Lines -= next - c.FirstLine
			c.FirstLine = next
		}
		next = max(next, c.FirstLine+c.Lines)

		last := c.FirstLine + c.Lines - 1
		s, ok := byStep[c.Step]
		if !ok {
			s = &JobLogStep{Step: c.Step, Name: c.StepName, FirstLine: c.FirstLine, LastLine: last}
			byStep[c.Step] = s
		}

		s.FirstLine, s.LastLine, s.Lines = min(s.FirstLine, c.FirstLine), max(s.LastLine, last), s.Lines+c.Lines
		if s.Name == "" {
			s.Name = c.StepName
		}
		if n := len(s.Ranges); n > 0 && s.Ranges[n-1].Last+1 == c.FirstLine {
			s.Ranges[n-1].Last = last
		} else {
			s.Ranges = append(s.Ranges, LogRange{First: c.FirstLine, Last: last})
		}
	}

	out := make([]JobLogStep, 0, len(byStep))
	for _, s := range byStep {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(x, y JobLogStep) int { return cmp.Compare(x.FirstLine, y.FirstLine) })

	return out, incomplete
}

// jobLogLines answers some of a job's lines, authorised on the job's own repository before a
// place is taken and before its node is asked.
func (a *API) jobLogLines(w http.ResponseWriter, r *http.Request, g *webauth.Grant, lease string) {
	if a.logs == nil {
		a.writeRefusal(w, refuseLogsNotOffered)

		return
	}

	first, last, err := readLogRange(r)
	if err != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, err.Error())

		return
	}
	if !a.logsAdmit(w, g, lease) {
		return
	}

	// ADMITTED BEFORE IT WAITS FOR A PLACE: a job the caller may not see takes nobody's.
	one := a.admitOneJob(g)
	if err := a.logs.logs.Admit(r.Context(), lease, one.Admit); err != nil {
		a.logRefusalOf(w, one, err)

		return
	}

	// A FEW NODE READS AT ONCE, each a command on a node's wire, two of them a person's, and a
	// wait for one bounded: a node that stopped answering holds a place for its read's bound.
	release, refusal := a.logs.asking.take(r.Context(), personKey(g))
	if release == nil {
		if refusal != nil {
			a.writeRefusal(w, refusal)
		}

		return
	}
	defer release()

	ctx, cancel := context.WithTimeout(r.Context(), logLinesReadWait)
	defer cancel()

	// ADMITTED AFRESH ONCE IT HAS A PLACE: the grant and the job's row may each have moved while it waited.
	one = a.admitOneJob(g)
	out, err := a.logs.logs.Lines(ctx, lease, one.Admit, first, last)
	if err != nil {
		a.logRefusalOf(w, one, err)

		return
	}

	out.Notice = LogNotice
	if out.Lines == nil {
		out.Lines = []JobLogLine{}
	}

	a.writeLogOnceAdmitted(w, r, g, lease, out)
}

// readLogRange reads a request's first and last line. A parameter given at all and not
// understood is refused, never read as none.
func readLogRange(r *http.Request) (int64, int64, error) {
	v := r.URL.Query()
	for k, vals := range v {
		if len(vals) != 1 {
			return 0, 0, errors.New("a parameter is given more than once")
		}
		if k != "first" && k != "last" {
			return 0, 0, errors.New("a parameter a job's lines do not take is given; they take first and last")
		}
	}

	read := func(k string) (int64, error) {
		s, ok := given(v, k)
		if !ok {
			return 0, errors.New(k + " is required")
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < 0 {
			return 0, errors.New(k + " must be a line number, 0 or more")
		}

		return n, nil
	}

	first, err := read("first")
	if err != nil {
		return 0, 0, err
	}
	last, err := read("last")
	if err != nil {
		return 0, 0, err
	}
	if last < first || last-first >= MaxLogLines {
		return 0, 0, errors.New("last must be at or after first, and at most 2,048 lines from it")
	}

	return first, last, nil
}

// personKey is who a grant acts for, every session of theirs together: GitHub's id where
// they count as a GitHub person, and their issuer's subject otherwise.
func personKey(g *webauth.Grant) string {
	if id, ok := g.Principal.GitHubID(); ok {
		return "github\x00" + strconv.FormatInt(id, 10)
	}

	return g.Principal.Issuer + "\x00" + g.Principal.Subject
}
