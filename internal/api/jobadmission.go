package api

import (
	"errors"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/webauth"
)

// admitJobs is how a grant is admitted to a job's history (#519): a job whose repository's ids are
// proved for its run by GitHub's ids alone, an owner the grant sees whole or the repository itself; a
// job not proved only to a fleet viewer whose scope names its recorded repository. A name is given to
// another repository once its holder is renamed or deleted, so a proved job's name admits nobody, and
// a reader of a name's later holder sees none of its earlier holder's jobs.
func (a *API) admitJobs(g *webauth.Grant) func(alloc.JobRepository) bool {
	scope, unproved := g.Scope(), a.unprovedSight(g)

	return func(j alloc.JobRepository) bool {
		if j.IDs != (alloc.RepositoryIDs{}) {
			return scope.SeesIDs(j.IDs.RepositoryID, j.IDs.OwnerID)
		}

		return unproved(j.Name) && scope.Sees(j.Name)
	}
}

// oneJob is a grant's admission to one job for one request (#519): admitJobs, remembering whether a job
// it refused was one it could not tell of, so the request answers could-not-tell, never a job that
// does not exist: an unproved job whose owner's organisation GitHub did not say whether the person
// owns, or a proved one whose name the grant holds without GitHub's ids for it.
type oneJob struct {
	admit, unknown func(alloc.JobRepository) bool
	couldNotTell   atomic.Bool
	// holds says the grant still holds when a refusal is written: an ended grant's job is one that does
	// not exist, whatever it could not tell.
	holds func() bool
}

func (a *API) admitOneJob(g *webauth.Grant) *oneJob {
	scope, unsure := g.Scope(), a.unprovedUnsure(g)

	return &oneJob{admit: a.admitJobs(g), holds: func() bool { return g.HoldsAt(a.now()) }, unknown: func(j alloc.JobRepository) bool {
		if j.IDs != (alloc.RepositoryIDs{}) {
			return scope.Unresolved(j.Name)
		}

		return unsure(j.Name) && scope.Sees(j.Name)
	}}
}

// Admit is admitJobs, noting a refusal it could not tell of.
func (o *oneJob) Admit(j alloc.JobRepository) bool {
	if o.admit(j) {
		return true
	}
	if o.unknown(j) {
		o.couldNotTell.Store(true)
	}

	return false
}

// refuseJob answers a job oneJob refused: could-not-tell where a refusal was, else one that does not
// exist.
func refuseJob(w http.ResponseWriter, o *oneJob) {
	if o.couldNotTell.Load() && o.holds() {
		WriteError(w, http.StatusServiceUnavailable, CodeUnavailable,
			"whether you may see the job could not be told; try again")

		return
	}
	WriteError(w, http.StatusNotFound, CodeNotFound, "no job you may see has that lease")
}

// unprovedUnsure says, of a recorded name, whether a grant may be shown an unproved job of it rests on
// whether the person owns its organisation, which GitHub was asked and did not answer.
func (a *API) unprovedUnsure(g *webauth.Grant) func(name string) bool {
	no := func(string) bool { return false }
	if a.fleet == nil || !a.fleet.orgAdmins || g.IsApplication() || g.IsToken() {
		return no
	}
	if id, ok := g.Principal.GitHubID(); ok && a.fleet.viewer(id) {
		return no
	}
	admin := g.OrgAdmin()
	if !admin.Asked {
		return no
	}

	return func(name string) bool {
		owner, _, _ := strings.Cut(name, "/")
		for _, o := range admin.Unknown {
			if strings.EqualFold(o, owner) {
				return true
			}
		}

		return false
	}
}

// unprovedSight is which recorded names a grant may be shown a job not proved by: every name for a
// fleet viewer the deployment lists, a name of an organisation they own for one who sees the fleet by
// owning one, and none for anyone else. Owning one served organisation sees another's fleet, but never
// another organisation's history by a name GitHub may have given away.
func (a *API) unprovedSight(g *webauth.Grant) func(name string) bool {
	if a.fleet == nil || g.IsApplication() || g.IsToken() {
		return func(string) bool { return false }
	}
	if id, ok := g.Principal.GitHubID(); ok && a.fleet.viewer(id) {
		return func(string) bool { return true }
	}
	if !a.fleet.orgAdmins {
		return func(string) bool { return false }
	}
	owned := g.OrgAdmin().Of

	return func(name string) bool {
		owner, _, ok := strings.Cut(name, "/")
		for _, o := range owned {
			if ok && strings.EqualFold(o, owner) {
				return true
			}
		}

		return false
	}
}

// readScopeOf is what a scoped read of a grant's own jobs reads (#519): its owners and repositories by
// GitHub's ids, and by name only those it may be shown a job not proved by.
func (a *API) readScopeOf(g *webauth.Grant) alloc.ReadScope {
	s, unproved := g.Scope(), a.unprovedSight(g)
	out := alloc.ReadScope{OwnerIDs: s.OwnerIDs(), RepositoryIDs: s.RepositoryIDs()}
	for _, o := range s.Owners() {
		if unproved(o + "/x") {
			out.Owners = append(out.Owners, o)
		}
	}
	for _, r := range s.Repositories() {
		if unproved(r) {
			out.Repos = append(out.Repos, r)
		}
	}

	return out
}

// mayStillAnswerJob says a request may still be answered with a job's history once it is encoded, or
// answers it: 404 where the grant ended or no longer admits the job (#519), its authority lost and the
// job then one that does not exist to it, and 503 where the request alone ran out of time.
func (a *API) mayStillAnswerJob(w http.ResponseWriter, r *http.Request, g *webauth.Grant, lease string,
	admission alloc.JobRepository,
) bool {
	// A JOB ADMITTED BY ITS NAME ALONE IS ADMITTED BY ITS ROW AS IT IS NOW: its repository may have been
	// proved since, to one the reader does not see.
	if admission.IDs == (alloc.RepositoryIDs{}) {
		now, err := a.jobs.Admission(r.Context(), lease)
		switch {
		case errors.Is(err, alloc.ErrLeaseNotFound) || (err != nil &&
			afterRead(r.Context(), g, a.now()) == refuseGrantEnded):
			WriteError(w, http.StatusNotFound, CodeNotFound, "no job you may see has that lease")

			return false
		case err != nil:
			WriteError(w, http.StatusServiceUnavailable, CodeUnavailable, "the job could not be read; try again")

			return false
		}
		admission = now
	}
	refusal, one := afterRead(r.Context(), g, a.now()), a.admitOneJob(g)
	switch {
	case refusal == refuseGrantEnded:
		WriteError(w, http.StatusNotFound, CodeNotFound, "no job you may see has that lease")

		return false
	case !one.Admit(admission):
		refuseJob(w, one)

		return false
	case refusal != nil:
		WriteError(w, http.StatusServiceUnavailable, CodeUnavailable, "the job could not be read in time; try again")

		return false
	}

	return true
}
