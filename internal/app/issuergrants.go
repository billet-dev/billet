package app

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	billetgithub "github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/server"
	"github.com/billet-dev/billet/internal/webauth"
)

// issuerGrantsEvery is how often an issuer's grant is resolved to GitHub's ids again: a name an
// operator configured is given to another repository once its holder is renamed or deleted, and a
// grant goes on admitting the holder it was resolved to until it is resolved again.
const issuerGrantsEvery = 5 * time.Minute

// issuerGrants is each issuer's configured grant resolved to GitHub's ids (#519), through the
// installation of the target serving each name's owner, kept for the edge to read without waiting on
// GitHub, since the edge builds a grant under its own lock. A name GitHub could not answer keeps no id
// and admits no job's history, could-not-tell; and a grant never resolved is its names alone.
type issuerGrants struct {
	targets []server.Target
	log     *slog.Logger

	mu       sync.Mutex
	resolved map[string]webauth.Scope
}

func newIssuerGrants(targets []server.Target, log *slog.Logger) *issuerGrants {
	return &issuerGrants{targets: targets, log: log, resolved: map[string]webauth.Scope{}}
}

// Of is route's grant as last resolved, or grant itself, by name alone, until it is.
func (g *issuerGrants) Of(route string, grant webauth.Scope) webauth.Scope {
	g.mu.Lock()
	defer g.mu.Unlock()

	if s, ok := g.resolved[route]; ok {
		return s
	}

	return grant
}

// run resolves every grant now and every issuerGrantsEvery until ctx ends.
func (g *issuerGrants) run(ctx context.Context, grants map[string]webauth.Scope) {
	tick := time.NewTicker(issuerGrantsEvery)
	defer tick.Stop()

	for {
		for route, grant := range grants {
			s := g.resolve(ctx, route, grant)
			g.mu.Lock()
			g.resolved[route] = s
			g.mu.Unlock()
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
		if reader := g.readerFor(o); reader != nil {
			id, err := reader.OwnerIdentity(ctx, o)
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
		if reader := g.readerFor(owner); reader != nil {
			got, err := reader.RepositoryIdentity(ctx, owner, name)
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

// readerFor is the target serving owner, as one that reads names' ids, or nil.
func (g *issuerGrants) readerFor(owner string) billetgithub.NameIdentities {
	for i := range g.targets {
		if !strings.EqualFold(g.targets[i].Config.Owner(), owner) {
			continue
		}
		if reader, ok := g.targets[i].Provisioner.(billetgithub.NameIdentities); ok {
			return reader
		}
	}

	return nil
}
