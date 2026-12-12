package api

import (
	"strings"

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
