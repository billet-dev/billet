package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/webauth"
)

// A TERMINAL IN A JOB'S VM FROM A BROWSER (#533, ADR-038): the person who triggered the run
// attempt the job ran in, by GitHub's numeric id, with write access to its repository now, on a
// tier that sets debug.ssh, signed in to billet in a browser. The edge opens it as a WebSocket;
// a browser cannot read why an upgrade was refused, so GET /api/v1/jobs/{lease}/terminal asks
// the same decision first and answers it in words.

// JobTerminals decides whose a job's VM's terminal is, as the SSH gateway does.
type JobTerminals interface {
	// Triggered is nil when the GitHub person id may open a terminal in the VM of the job on
	// lease now. A no wraps ErrTerminalNotOffered, ErrTerminalNotRunning or ErrTerminalRefused;
	// any other error is could-not-tell, and is never shown.
	Triggered(ctx context.Context, lease string, id int64) error
}

// The noes JobTerminals tells apart, each answered in billet's words.
var (
	// ErrTerminalNotOffered says the job's tier offers no terminal (it does not set debug.ssh).
	ErrTerminalNotOffered = errors.New("the job's tier offers no terminal")
	// ErrTerminalNotRunning says the job's VM is not running, or its lease has ended.
	ErrTerminalNotRunning = errors.New("the job's VM is not running")
	// ErrTerminalRefused says the person is not the one GitHub records as triggering the run
	// attempt, or may not write to its repository now, or the run is a fork's or an App's.
	ErrTerminalRefused = errors.New("the terminal is not this person's")
)

// terminalsPerMinute bounds how often one person asks the preflight: the decision behind it
// can ask GitHub, within the authority's own caches.
const terminalsPerMinute = 30

// JobTerminal is what the preflight answers: where the terminal is opened.
type JobTerminal struct {
	// Attach is the path of the WebSocket the terminal is opened on, at the edge's own origin,
	// upgraded with the billet.attach.v1 subprotocol.
	Attach string `json:"attach"`
}

var (
	refuseTerminalNotSession = &Refusal{http.StatusForbidden, CodeForbidden,
		"a terminal in a job's VM is opened from a browser signed in to billet, never with a token or a key"}
	refuseTerminalNoGitHub = &Refusal{http.StatusForbidden, CodeForbidden,
		"a terminal in a job's VM is its triggering person's, by their GitHub account, and you are signed " +
			"in without one"}
	refuseTerminalsNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this deployment offers no terminal in a job's VM"}
	refuseTerminalTierNone = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this job's tier offers no terminal in its VM"}
	refuseTerminalNotRunning = &Refusal{http.StatusConflict, CodeConflict, "this job's VM is not running"}
	refuseTerminalNotYours   = &Refusal{http.StatusForbidden, CodeForbidden,
		"a terminal in this job's VM is only for the person who triggered its run, with write access to " +
			"its repository now"}
	refuseTerminalUnknown = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"whether you may open a terminal in this job's VM could not be told just now; try again"}
	refuseTerminalsTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"you asked about terminals too often; try again in a minute"}
	refuseTerminalNoJob = &Refusal{http.StatusNotFound, CodeNotFound, "no job you may see has that lease"}
)

// WithJobTerminals decides jobs' terminals with t (#533).
func WithJobTerminals(t JobTerminals) Option {
	return func(a *API) {
		a.terminals = t
		a.terminalAsks = perPerson{now: a.now, span: time.Minute, limit: terminalsPerMinute}
	}
}

// JobTerminal is nil when g may open a terminal in the VM of the job on lease now, and
// otherwise the refusal that says why, in billet's words: the one decision the preflight
// answers and the edge's attach asks at its open and every recheck. In order: a browser's
// session (never a billet token, an application's key or an issuer's bearer token), a GitHub
// account, a job the grant may see (another's answers as one that does not exist), and then
// the authority, which reads the ledger, then the run attempt, then the permission last.
func (a *API) JobTerminal(ctx context.Context, g *webauth.Grant, lease string) *Refusal {
	p := g.Principal

	if p.Kind == webauth.KindApplication || p.TokenID != "" || p.SessionID == "" {
		return refuseTerminalNotSession
	}

	id, ok := p.GitHubID()
	if !ok {
		return refuseTerminalNoGitHub
	}

	if a.terminals == nil {
		return refuseTerminalsNotOffered
	}

	if !validLease(lease) {
		return refuseTerminalNoJob
	}

	// AUTHORISED ON THE JOB'S OWN ROW before the authority reads anything of it.
	one := a.admitOneJob(g)
	rec, err := a.jobs.Record(ctx, lease, one.Admit)
	if errors.Is(err, jobrecord.ErrNotAdmitted) || (err == nil && !one.Admit(rec.Admission)) {
		if one.couldNotTell.Load() {
			return refuseTerminalUnknown
		}

		return refuseTerminalNoJob
	}

	switch {
	case errors.Is(err, alloc.ErrLeaseNotFound):
		return refuseTerminalNoJob
	case err != nil:
		return refuseTerminalUnknown
	case rec.Admission.IDs == (alloc.RepositoryIDs{}):
		// ONLY A JOB ADMITTED BY GITHUB'S IDS (#519): the authority reads the row again, and a job proved
		// between the two reads would be decided of a repository the caller was never admitted to. The
		// authority refuses an unproved job all the same; until it is proved, could-not-tell.
		return refuseTerminalUnknown
	}

	err = a.terminals.Triggered(ctx, lease, id)

	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrTerminalNotOffered):
		return refuseTerminalTierNone
	case errors.Is(err, ErrTerminalNotRunning):
		return refuseTerminalNotRunning
	case errors.Is(err, ErrTerminalRefused):
		return refuseTerminalNotYours
	default:
		return refuseTerminalUnknown
	}
}

// jobTerminal serves GET /api/v1/jobs/{lease}/terminal.
func (a *API) jobTerminal(w http.ResponseWriter, r *http.Request, g *webauth.Grant, lease string) {
	if len(r.URL.Query()) != 0 {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "a job's terminal takes no parameter")

		return
	}

	if a.terminals != nil && !a.terminalAsks.take(personKey(g)) {
		a.writeRefusal(w, refuseTerminalsTooMany)

		return
	}

	if refused := a.JobTerminal(r.Context(), g, lease); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, JobTerminal{Attach: "/api/v1/jobs/" + lease + "/attach"})
}
