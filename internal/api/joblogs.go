package api

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/jobrecord"
	"github.com/junioryono/billet/internal/webauth"
)

// LogNotice is said wherever a line a job wrote is answered (ADR-031).
const LogNotice = "What the job wrote to its log. A job can write anything there; billet does not act on it."

// The logs' bounds: the most lines one read asks a node for (nodeapi.MaxLogReadLines), how
// many reads one person makes a minute, and how many are asked of nodes at once.
const (
	MaxLogLines      = 2048
	logsPerMinute    = 120
	logsAskedAtOnce  = 8
	logLinesReadWait = 30 * time.Second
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
	// Chunks is the job's chunks as the index holds them, in line order, and whether the
	// index's bound cut them short.
	Chunks(ctx context.Context, lease string, admit func(repo string) bool) ([]LogChunk, bool, error)
	// Lines is the job's lines from first to last, inclusive, as its node holds them;
	// ErrLogNodeAway for a node not connected.
	Lines(ctx context.Context, lease string, admit func(repo string) bool, first, last int64) (JobLogLines, error)
}

// LogChunk is one chunk of a job's log as the index holds it.
type LogChunk struct {
	FirstLine, Lines, Step int64
	StepName               string
}

// JobLog is a job's log as the control plane's index holds it: its steps, each with the
// range of its lines, whose text is read from the node that ran the job.
type JobLog struct {
	Notice string       `json:"notice"`
	Steps  []JobLogStep `json:"steps"`
	// Cut says the job's log holds more chunks than one answer names, so its last steps
	// are left out or end early.
	Cut bool `json:"cut"`
}

// JobLogStep is one step's lines, numbered from 0 across the job. Name is the step's name
// as the runner's own log gave it, which the job could have written; empty for the runner's
// setup and cleanup.
type JobLogStep struct {
	Step      int64  `json:"step"`
	Name      string `json:"name"`
	FirstLine int64  `json:"first_line"`
	LastLine  int64  `json:"last_line"`
	Lines     int64  `json:"lines"`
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
		"this control plane's edge reads no job's log"}
	refuseLogsTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"too many reads of jobs' logs just now; try again in a minute"}
	refuseLogsUnreadable = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the job's log could not be read; try again"}
	refuseLogNodeAway = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the node that ran this job cannot be asked for its log now; try again"}
)

// jobLogs bounds what is asked of the logs: a person's reads a minute, and the reads asked of
// nodes at once.
type jobLogs struct {
	logs   JobLogs
	people perPerson
	asking chan struct{}
}

func newJobLogs(l JobLogs, now func() time.Time) *jobLogs {
	return &jobLogs{logs: l, people: perPerson{now: now, span: time.Minute, limit: logsPerMinute},
		asking: make(chan struct{}, logsAskedAtOnce)}
}

// WithJobLogs reads jobs' logs from l (#534, ADR-031).
func WithJobLogs(l JobLogs) Option {
	return func(a *API) { a.logs = newJobLogs(l, a.now) }
}

// logsAdmit is the logs' first ask of every request: offered at all, the lease a lease, and
// the person within their reads a minute. A refusal is written and false answered.
func (a *API) logsAdmit(w http.ResponseWriter, g *webauth.Grant, lease string) bool {
	switch {
	case a.logs == nil:
		a.writeRefusal(w, refuseLogsNotOffered)

		return false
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

// jobLog answers a job's steps, authorised on the job's own repository first.
func (a *API) jobLog(w http.ResponseWriter, r *http.Request, g *webauth.Grant, lease string) {
	if len(r.URL.Query()) != 0 {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "a job's log takes no parameter")

		return
	}
	if !a.logsAdmit(w, g, lease) {
		return
	}

	chunks, cut, err := a.logs.logs.Chunks(r.Context(), lease, g.Scope().Sees)
	if err != nil {
		a.logRefusal(w, err)

		return
	}

	WriteJSON(w, http.StatusOK, JobLog{Notice: LogNotice, Steps: stepsOf(chunks), Cut: cut})
}

// stepsOf is a job's steps from its chunks: each step's first and last line and how many it
// holds, in the order of their first lines, named by the first chunk that gave a name.
func stepsOf(chunks []LogChunk) []JobLogStep {
	byStep := map[int64]*JobLogStep{}
	for _, c := range chunks {
		last := c.FirstLine + c.Lines - 1
		s, ok := byStep[c.Step]
		if !ok {
			byStep[c.Step] = &JobLogStep{Step: c.Step, Name: c.StepName, FirstLine: c.FirstLine, LastLine: last,
				Lines: c.Lines}

			continue
		}
		s.FirstLine, s.LastLine, s.Lines = min(s.FirstLine, c.FirstLine), max(s.LastLine, last), s.Lines+c.Lines
		if s.Name == "" {
			s.Name = c.StepName
		}
	}

	out := make([]JobLogStep, 0, len(byStep))
	for _, s := range byStep {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(x, y JobLogStep) int { return cmp.Compare(x.FirstLine, y.FirstLine) })

	return out
}

// jobLogLines answers some of a job's lines, authorised on the job's own repository before
// its node is asked.
func (a *API) jobLogLines(w http.ResponseWriter, r *http.Request, g *webauth.Grant, lease string) {
	first, last, err := readLogRange(r)
	if err != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, err.Error())

		return
	}
	if !a.logsAdmit(w, g, lease) {
		return
	}

	// A FEW NODE READS AT ONCE, each a command on a node's wire.
	select {
	case a.logs.asking <- struct{}{}:
		defer func() { <-a.logs.asking }()
	case <-r.Context().Done():
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), logLinesReadWait)
	defer cancel()

	out, err := a.logs.logs.Lines(ctx, lease, g.Scope().Sees, first, last)
	if err != nil {
		a.logRefusal(w, err)

		return
	}

	out.Notice = LogNotice
	if out.Lines == nil {
		out.Lines = []JobLogLine{}
	}

	WriteJSON(w, http.StatusOK, out)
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
