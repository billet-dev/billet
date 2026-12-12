package app

import (
	"context"
	"log/slog"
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
	// owners and repositories are GitHub's answers, one table for every route since which name is
	// which account or repository is GitHub's fact and no route's: each name bound to one id and each
	// id to one name, as GitHub binds them now (bindOwner, bindRepository).
	owners       map[string]binding
	repositories map[string]binding
	// bindings is each route's bindings of names to ids as last in effect, and gens their generation,
	// which moves whenever they change; told the generation each route was last told to the edge at.
	bindings map[string]string
	gens     map[string]uint64
	told     map[string]uint64
}

// binding is GitHub's ids for one name (an owner's, ownerID zero), and when GitHub gave them.
type binding struct {
	id, ownerID int64
	at          time.Time
}

func newIssuerGrants(targets []server.Target, log *slog.Logger) *issuerGrants {
	return &issuerGrants{targets: targets, log: log, now: time.Now, watchEvery: issuerGrantsWatch,
		owners: map[string]binding{}, repositories: map[string]binding{}, bindings: map[string]string{},
		gens: map[string]uint64{}, told: map[string]uint64{}}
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
	now := g.now()
	fresh := func(table map[string]binding, name string) (binding, bool) {
		b, ok := table[strings.ToLower(name)]

		return b, ok && now.Sub(b.at) <= issuerGrantsFresh
	}

	names := grant.Owners()
	owners := make([]webauth.Owner, 0, len(names))
	for _, o := range names {
		owner := webauth.Owner{Name: o}
		if b, ok := fresh(g.owners, o); ok {
			owner.ID = b.id
		}
		owners = append(owners, owner)
	}
	full := grant.Repositories()
	repos := make([]webauth.Repository, 0, len(full))
	for _, r := range full {
		repo := webauth.Repository{Name: r}
		if b, ok := fresh(g.repositories, r); ok {
			repo.ID, repo.OwnerID = b.id, b.ownerID
		}
		repos = append(repos, repo)
	}

	s := webauth.NewScopeOf(owners, repos)

	// THE GENERATION MOVES WHENEVER A BINDING DOES, a repository's owner id among them, compared whole,
	// never by a hash of them.
	if b := bindingsOf(owners, repos); b != g.bindings[route] || g.gens[route] == 0 {
		g.bindings[route] = b
		g.gens[route]++
	}

	return s, g.gens[route]
}

// bindingsOf is a grant's names and the ids each is bound to, written out whole, in the grant's order.
func bindingsOf(owners []webauth.Owner, repos []webauth.Repository) string {
	var b strings.Builder
	for _, o := range owners {
		b.WriteString("o" + strings.ToLower(o.Name) + "=" + strconv.FormatInt(o.ID, 10) + "\x00")
	}
	for _, r := range repos {
		b.WriteString("r" + strings.ToLower(r.Name) + "=" + strconv.FormatInt(r.ID, 10) + "/" +
			strconv.FormatInt(r.OwnerID, 10) + "\x00")
	}

	return b.String()
}

// loginOf is a repository's full name's owner, lower-cased.
func loginOf(repository string) string {
	owner, _, _ := strings.Cut(strings.ToLower(repository), "/")

	return owner
}

// bindOwner records GitHub's answer that the login owner is the account id, as of at. GITHUB GIVES
// EACH LOGIN ONE ACCOUNT AND EACH ACCOUNT ONE LOGIN NOW, so every binding it contradicts goes, whatever
// route asked for it: another account under that login, that account under another login, and any
// repository bound to that login under another account or to that account under another login.
// g.mu is held.
func (g *issuerGrants) bindOwner(owner string, id int64, at time.Time) {
	owner = strings.ToLower(owner)
	for name, b := range g.owners {
		if name != owner && b.id == id {
			delete(g.owners, name)
		}
	}
	for name, b := range g.repositories {
		if (loginOf(name) == owner) != (b.ownerID == id) {
			delete(g.repositories, name)
		}
	}
	g.owners[owner] = binding{id: id, at: at}
}

// bindRepository records GitHub's answer that the repository named full is the repository id, its
// owner's account ownerID, as of at. GITHUB GIVES EACH NAME ONE REPOSITORY AND EACH REPOSITORY ONE
// NAME NOW, so another repository under that name and that repository under another name go; and the
// answer says its owner's login is that account now, which bindOwner holds every route to. g.mu is
// held.
func (g *issuerGrants) bindRepository(full string, id, ownerID int64, at time.Time) {
	full = strings.ToLower(full)
	for name, b := range g.repositories {
		if name != full && b.id == id {
			delete(g.repositories, name)
		}
	}
	g.bindOwner(loginOf(full), ownerID, at)
	g.repositories[full] = binding{id: id, ownerID: ownerID, at: at}
}

// observeOwner and observeRepository record GitHub's answer for a name as of now, each in one critical
// section, so nothing reads an answer without what it contradicts gone.
func (g *issuerGrants) observeOwner(owner string, id int64) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.bindOwner(owner, id, g.now())
}

func (g *issuerGrants) observeRepository(full string, id, ownerID int64) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.bindRepository(full, id, ownerID, g.now())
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
		reader, budget := g.readerFor(o, "")
		if reader == nil || g.inReserve(route, o, budget) {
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
		g.observeOwner(o, id)
	}

	for _, r := range grant.Repositories() {
		owner, name, _ := strings.Cut(r, "/")
		reader, budget := g.readerFor(owner, name)
		if reader == nil || g.inReserve(route, r, budget) {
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
		g.observeRepository(r, got.ID, got.OwnerID)
	}

	s, _ := g.Of(route, grant)

	return s
}

// inReserve says whether reader's installation is down to the reserve scheduling needs, when a lookup
// of name asks nothing and its last answer is kept until stale, as every background reader of GitHub
// keeps it.
func (g *issuerGrants) inReserve(route, name string, budget server.RESTHeadroom) bool {
	if !server.InReserve(budget, g.now()) {
		return false
	}
	g.log.Warn("an issuer's name was not looked up while its installation is down to the reserve scheduling "+
		"needs", "issuer", route, "name", name)

	return true
}

// readerFor is the target serving owner's repository named repository (or, with none named, owner
// itself), as one that reads names' ids, and its installation's budget, or nil: a target of that repository alone first, whose
// installation holds it, then one of its owner whole.
func (g *issuerGrants) readerFor(owner, repository string) (billetgithub.NameIdentities, server.RESTHeadroom) {
	for _, exact := range []bool{true, false} {
		for i := range g.targets {
			c := g.targets[i].Config
			if !strings.EqualFold(c.Owner(), owner) || exact != (c.RepositoryName() != "") ||
				(exact && !strings.EqualFold(c.RepositoryName(), repository)) {
				continue
			}
			if reader, ok := g.targets[i].Provisioner.(billetgithub.NameIdentities); ok {
				// ITS BUDGET IS ITS INSTALLATION'S, as every target counting against it last saw it.
				return reader, server.InstallationBudget(g.targets, g.targets[i])
			}
		}
	}

	return nil, nil
}
