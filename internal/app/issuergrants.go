package app

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	billetgithub "github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/server"
	"github.com/billet-dev/billet/internal/webauth"
)

// issuerGrantsEvery is how often an issuer's names are looked up again: a name an operator configured
// is given to another repository once its holder is renamed or deleted. Each name's answer is believed
// for issuerGrantsFresh from when GitHub gave it, after which the name admits no job's history until it
// is answered again; one lookup takes at most issuerGrantsResolveWithin, so a slow one starves no other;
// and every issuerGrantsWatch, whatever a lookup is doing, a grant whose ids changed or expired is told
// to the edge, so standing grants are rescoped then.
const (
	issuerGrantsEvery         = 5 * time.Minute
	issuerGrantsFresh         = 3 * issuerGrantsEvery
	issuerGrantsResolveWithin = 15 * time.Second
	issuerGrantsWatch         = time.Minute
)

// issuerGrants is each issuer's configured grant resolved to GitHub's ids (#519), through the
// installation of the target serving each name's owner, kept for the edge to read without waiting on
// GitHub, since the edge builds a grant under its own lock. A name GitHub has not answered for within
// issuerGrantsFresh carries no id and admits no job's history, could-not-tell.
type issuerGrants struct {
	targets []server.Target
	log     *slog.Logger
	now     func() time.Time
	// watchEvery is how often a grant that changed or expired is told, issuerGrantsWatch.
	watchEvery time.Duration
	// notify, when set before run, is told of each route whose grant in effect changed, so standing
	// grants scoped by what it was are rescoped.
	notify func(route string)

	mu sync.Mutex
	// observed is each route's names as GitHub last answered them; bindings each route's bindings of
	// names to ids as last in effect, and gens their generation, which moves whenever they change;
	// told the generation each route was last told to the edge at.
	observed map[string]map[string]observation
	bindings map[string]string
	gens     map[string]uint64
	told     map[string]uint64
}

// observation is GitHub's ids for one name, and when GitHub gave them.
type observation struct {
	id, ownerID int64
	at          time.Time
}

func newIssuerGrants(targets []server.Target, log *slog.Logger) *issuerGrants {
	return &issuerGrants{targets: targets, log: log, now: time.Now, watchEvery: issuerGrantsWatch,
		observed: map[string]map[string]observation{}, bindings: map[string]string{}, gens: map[string]uint64{},
		told: map[string]uint64{}}
}

// Of is route's grant as GitHub's answers fresh now resolve it, and its generation, which differs
// whenever which name is bound to which id does.
func (g *issuerGrants) Of(route string, grant webauth.Scope) (webauth.Scope, uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.effectiveLocked(route, grant)
}

// effectiveLocked is Of with g.mu held.
func (g *issuerGrants) effectiveLocked(route string, grant webauth.Scope) (webauth.Scope, uint64) {
	obs, now := g.observed[route], g.now()
	fresh := func(key string) (observation, bool) {
		o, ok := obs[key]

		return o, ok && now.Sub(o.at) <= issuerGrantsFresh
	}

	names := grant.Owners()
	owners := make([]webauth.Owner, 0, len(names))
	for _, o := range names {
		owner := webauth.Owner{Name: o}
		if seen, ok := fresh(ownerKey(o)); ok {
			owner.ID = seen.id
		}
		owners = append(owners, owner)
	}
	full := grant.Repositories()
	repos := make([]webauth.Repository, 0, len(full))
	for _, r := range full {
		repo := webauth.Repository{Name: r}
		if seen, ok := fresh(repositoryKey(r)); ok {
			repo.ID, repo.OwnerID = seen.id, seen.ownerID
		}
		repos = append(repos, repo)
	}

	s := webauth.NewScopeOf(owners, repos)

	// THE GENERATION MOVES WHENEVER THE BINDINGS DO, compared whole, never by a hash of them.
	if b := bindingsOf(s); b != g.bindings[route] || g.gens[route] == 0 {
		g.bindings[route] = b
		g.gens[route]++
	}

	return s, g.gens[route]
}

// bindingsOf is a scope's bindings of names to ids, written out whole.
func bindingsOf(s webauth.Scope) string {
	var b strings.Builder
	write := func(kind string, bindings map[int64]string) {
		for _, id := range sortedIDs(bindings) {
			b.WriteString(kind + strconv.FormatInt(id, 10) + "=" + bindings[id] + "\x00")
		}
	}
	write("o", s.OwnerBindings())
	write("r", s.RepositoryBindings())

	return b.String()
}

func sortedIDs(m map[int64]string) []int64 {
	out := make([]int64, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	slices.Sort(out)

	return out
}

func ownerKey(name string) string      { return "o:" + strings.ToLower(name) }
func repositoryKey(name string) string { return "r:" + strings.ToLower(name) }

// observe records GitHub's answer for one of route's names, as of now.
func (g *issuerGrants) observe(route, key string, id, ownerID int64) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.observed[route] == nil {
		g.observed[route] = map[string]observation{}
	}
	g.observed[route][key] = observation{id: id, ownerID: ownerID, at: g.now()}
}

// observeRepository records GitHub's answer for repository, owner's, and, in the same critical section
// so nothing reads one without the other, drops every answer of every route it contradicts: GitHub
// gives each name one id and each id one name now, so an answer binding the repository's name, its
// id, its owner's name or its owner's id otherwise is not GitHub's now.
func (g *issuerGrants) observeRepository(route, repository, owner string, id, ownerID int64) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.observed[route] == nil {
		g.observed[route] = map[string]observation{}
	}
	g.observed[route][repositoryKey(repository)] = observation{id: id, ownerID: ownerID, at: g.now()}

	name, ownerName, under := repositoryKey(repository), ownerKey(owner), repositoryKey(owner+"/")
	for _, obs := range g.observed {
		for key, o := range obs {
			isOwner := strings.HasPrefix(key, "o:")
			switch {
			case key == name && o.id != id, // the repository's name, another repository's now
				!isOwner && key != name && o.id == id,                              // the repository's id under another name
				key == ownerName && o.id != ownerID,                                // the owner's name, another account's now
				isOwner && key != ownerName && o.id == ownerID,                     // the owner's id under another login
				strings.HasPrefix(key, under) && o.ownerID != ownerID,              // its owner's name under another id
				!isOwner && !strings.HasPrefix(key, under) && o.ownerID == ownerID: // its owner's id, another name
				delete(obs, key)
			}
		}
	}
}

// tell tells notify of each route whose grant in effect changed since it was last told.
func (g *issuerGrants) tell(grants map[string]webauth.Scope) {
	var moved []string
	g.mu.Lock()
	for route, grant := range grants {
		if _, gen := g.effectiveLocked(route, grant); g.told[route] != gen {
			g.told[route] = gen
			moved = append(moved, route)
		}
	}
	g.mu.Unlock()

	if g.notify == nil {
		return
	}
	for _, route := range moved {
		g.notify(route)
	}
}

// run looks every grant's names up now and every issuerGrantsEvery, and tells the edge of a grant
// that changed after each route's lookups and every issuerGrantsWatch besides, until ctx ends.
func (g *issuerGrants) run(ctx context.Context, grants map[string]webauth.Scope) {
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		tick := time.NewTicker(g.watchEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				g.tell(grants)
			}
		}
	}()
	defer func() { <-watched }()

	tick := time.NewTicker(issuerGrantsEvery)
	defer tick.Stop()

	for {
		for route, grant := range grants {
			g.resolve(ctx, route, grant)
			g.tell(grants)
		}

		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// resolve looks up GitHub's ids for each owner and repository grant names, through the target serving
// the owner, and answers the grant as resolved now; a name GitHub did not answer keeps its last answer
// until that is stale.
func (g *issuerGrants) resolve(ctx context.Context, route string, grant webauth.Scope) webauth.Scope {
	for _, o := range grant.Owners() {
		reader := g.readerFor(o, "")
		if reader == nil {
			continue
		}
		within, cancel := context.WithTimeout(ctx, issuerGrantsResolveWithin)
		id, err := reader.OwnerIdentity(within, o)
		cancel()
		if err != nil {
			g.log.Warn("an issuer's owner could not be resolved to GitHub's id; it admits no job's history "+
				"once its last answer is stale", "issuer", route, "owner", o, "error", err)

			continue
		}
		g.observe(route, ownerKey(o), id, 0)
	}

	for _, r := range grant.Repositories() {
		owner, name, _ := strings.Cut(r, "/")
		reader := g.readerFor(owner, name)
		if reader == nil {
			continue
		}
		within, cancel := context.WithTimeout(ctx, issuerGrantsResolveWithin)
		got, err := reader.RepositoryIdentity(within, owner, name)
		cancel()
		if err != nil {
			g.log.Warn("an issuer's repository could not be resolved to GitHub's ids; it admits no job's "+
				"history once its last answer is stale", "issuer", route, "repository", r, "error", err)

			continue
		}
		g.observeRepository(route, r, owner, got.ID, got.OwnerID)
	}

	s, _ := g.Of(route, grant)

	return s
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
