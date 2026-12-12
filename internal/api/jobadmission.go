package api

import (
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/webauth"
)

// admitJobs is how a grant is admitted to a job's history (#519): a job whose repository's ids are
// proved for its run by GitHub's ids alone, an owner the grant sees whole or the repository itself; a
// job not proved only to a fleet viewer whose scope names its recorded repository. A name is given to
// another repository once its holder is renamed or deleted, so a proved job's name admits nobody, and
// a reader of a name's later holder sees none of its earlier holder's jobs.
func (a *API) admitJobs(g *webauth.Grant) func(alloc.JobRepository) bool {
	scope, fleet := g.Scope(), a.seesFleet(g)

	return func(j alloc.JobRepository) bool {
		if j.IDs != (alloc.RepositoryIDs{}) {
			return scope.SeesIDs(j.IDs.RepositoryID, j.IDs.OwnerID)
		}

		return fleet && scope.Sees(j.Name)
	}
}

// readScopeOf is what a scoped read of a grant's own jobs reads: its owners and repositories, by name
// and by GitHub's ids (#519).
func readScopeOf(s webauth.Scope) alloc.ReadScope {
	return alloc.ReadScope{Owners: s.Owners(), Repos: s.Repositories(), OwnerIDs: s.OwnerIDs(),
		RepositoryIDs: s.RepositoryIDs()}
}
