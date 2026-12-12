package app

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	billetgithub "github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/server"
	"github.com/billet-dev/billet/internal/webauth"
)

// issuerGrantsEvery is how often an issuer's grant is resolved to GitHub's ids again: a name an
// operator configured is given to another repository once its holder is renamed or deleted, and a
// grant goes on admitting the holder it was resolved to until it is resolved again. A resolution is
// believed for issuerGrantsFresh, after which the grant is its names alone, admitting no job's
// history, until it is resolved again; and one name's lookup takes at most
// issuerGrantsResolveWithin, so a slow one starves no other.
const (
	issuerGrantsEvery         = 5 * time.Minute
	issuerGrantsFresh         = 3 * issuerGrantsEvery
	issuerGrantsResolveWithin = 15 * time.Second
)

// issuerGrants is each issuer's configured grant resolved to GitHub's ids (#519), through the
// installation of the target serving each name's owner, kept for the edge to read without waiting on
// GitHub, since the edge builds a grant under its own lock. A name GitHub could not answer keeps no id
// and admits no job's history, could-not-tell; and a grant never resolved is its names alone.
type issuerGrants struct {
	targets []server.Target
	log     *slog.Logger
	now     func() time.Time
	// notify, when set before run, is told of each route whose resolution moved, after it is
	// published, so standing grants scoped by the last one are rescoped.
	notify func(route string)

	mu       sync.Mutex
	resolved map[string]resolvedGrant
}

// resolvedGrant is one route's grant as resolved, when, and its generation, which moves whenever
// what it resolved to changes.
type resolvedGrant struct {
	scope webauth.Scope
	at    time.Time
	gen   uint64
}

func newIssuerGrants(targets []server.Target, log *slog.Logger) *issuerGrants {
	return &issuerGrants{targets: targets, log: log, now: time.Now, resolved: map[string]resolvedGrant{}}
}

// Of is route's grant as last resolved while that is fresh, else grant itself, by name alone, and the
// generation of what is answered: a resolution gone stale answers a generation of its own, so a grant
// scoped by it is rescoped to the names alone.
func (g *issuerGrants) Of(route string, grant webauth.Scope) (webauth.Scope, uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()

	r, ok := g.resolved[route]
	switch {
	case !ok:
		return grant, 0
	case g.now().Sub(r.at) > issuerGrantsFresh:
		return grant, r.gen | 1<<63
	}

	return r.scope, r.gen
}

// publish records route's grant as resolved now, moving its generation where what it resolved to
// changed, and says whether it did.
func (g *issuerGrants) publish(route string, s webauth.Scope) bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	r := g.resolved[route]
	moved := !sameScope(r.scope, s) || r.at.IsZero()
	if moved {
		r.gen++
	}
	r.scope, r.at = s, g.now()
	g.resolved[route] = r

	return moved
}

// sameScope says two scopes see the same names, each bound to the same id.
func sameScope(a, b webauth.Scope) bool {
	return slices.Equal(a.Owners(), b.Owners()) && slices.Equal(a.Repositories(), b.Repositories()) &&
		maps.Equal(a.OwnerBindings(), b.OwnerBindings()) && maps.Equal(a.RepositoryBindings(), b.RepositoryBindings())
}

// run resolves every grant now and every issuerGrantsEvery until ctx ends.
func (g *issuerGrants) run(ctx context.Context, grants map[string]webauth.Scope) {
	tick := time.NewTicker(issuerGrantsEvery)
	defer tick.Stop()

	for {
		for route, grant := range grants {
			if g.publish(route, g.resolve(ctx, route, grant)) && g.notify != nil {
				g.notify(route)
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// resolve is grant with GitHub's id for each owner and repository it names that the target serving the
// owner answered for, and none for one it could not.
func (g *issuerGrants) resolve(ctx context.Context, route string, grant webauth.Scope) webauth.Scope {
	names := grant.Owners()
	owners := make([]webauth.Owner, 0, len(names))
	for _, o := range names {
		owner := webauth.Owner{Name: o}
		if reader := g.readerFor(o, ""); reader != nil {
			within, cancel := context.WithTimeout(ctx, issuerGrantsResolveWithin)
			id, err := reader.OwnerIdentity(within, o)
			cancel()
			if err == nil {
				owner.ID = id
			} else {
				g.log.Warn("an issuer's owner could not be resolved to GitHub's id; it admits no job's history "+
					"until it is", "issuer", route, "owner", o, "error", err)
			}
		}
		owners = append(owners, owner)
	}

	full := grant.Repositories()
	repos := make([]webauth.Repository, 0, len(full))
	for _, r := range full {
		repo := webauth.Repository{Name: r}
		owner, name, _ := strings.Cut(r, "/")
		if reader := g.readerFor(owner, name); reader != nil {
			within, cancel := context.WithTimeout(ctx, issuerGrantsResolveWithin)
			got, err := reader.RepositoryIdentity(within, owner, name)
			cancel()
			if err == nil {
				repo.ID, repo.OwnerID = got.ID, got.OwnerID
			} else {
				g.log.Warn("an issuer's repository could not be resolved to GitHub's ids; it admits no job's "+
					"history until it is", "issuer", route, "repository", r, "error", err)
			}
		}
		repos = append(repos, repo)
	}

	return webauth.NewScopeOf(owners, repos)
}

// readerFor is the target serving owner's repository named repository (or, with none named, owner
// itself), as one that reads names' ids, or nil: a target of that repository alone first, whose
// installation holds it, then one of its owner whole.
func (g *issuerGrants) readerFor(owner, repository string) billetgithub.NameIdentities {
	for _, exact := range []bool{true, false} {
		for i := range g.targets {
			c := g.targets[i].Config
			if !strings.EqualFold(c.Owner(), owner) || exact != (c.RepositoryName() != "") ||
				(exact && !strings.EqualFold(c.RepositoryName(), repository)) {
				continue
			}
			if reader, ok := g.targets[i].Provisioner.(billetgithub.NameIdentities); ok {
				return reader
			}
		}
	}

	return nil
}
