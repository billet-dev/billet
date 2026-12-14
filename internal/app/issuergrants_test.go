package app

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	billetgithub "github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/server"
	"github.com/billet-dev/billet/internal/webauth"
)

// namesReader answers GitHub's ids for the names it knows, and could-not-tell for any other.
type namesReader struct {
	server.Provisioner

	repos  map[string]billetgithub.VisibleRepository
	owners map[string]int64
}

func (n namesReader) RepositoryIdentity(_ context.Context, owner, repository string,
) (billetgithub.VisibleRepository, error) {
	if r, ok := n.repos[owner+"/"+repository]; ok {
		return r, nil
	}

	return billetgithub.VisibleRepository{}, errors.New("502")
}

func (n namesReader) OwnerIdentity(_ context.Context, login string) (int64, error) {
	if id, ok := n.owners[login]; ok {
		return id, nil
	}

	return 0, errors.New("502")
}

// AN ISSUER'S GRANT IS RESOLVED TO GITHUB'S IDS THROUGH THE TARGET SERVING EACH NAME (#519): a name its
// target answered for carries its ids, one it could not answer for, or no target serves, carries none and
// admits no job's history; and before a first resolution the grant is its names alone.
func TestAnIssuersGrantIsResolvedThroughTheTargetServingEachName(t *testing.T) {
	t.Parallel()

	acme := namesReader{repos: map[string]billetgithub.VisibleRepository{
		"acme/api": {FullName: "acme/api", ID: 501, OwnerID: 10}}, owners: map[string]int64{"acme": 10}}
	targets := []server.Target{{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: acme}}
	g := newIssuerGrants(targets, slog.New(slog.DiscardHandler))

	grant := webauth.NewScope([]string{"acme", "globex"}, []string{"acme/api", "acme/gone", "globex/x"})
	if before, _ := g.Of("corp", grant); before.SeesIDs(501, 10) || before.SeesIDs(999, 10) {
		t.Error("a grant never resolved admits a job's history by ids")
	}

	resolved := g.resolve(t.Context(), "corp", grant)
	for _, tc := range []struct {
		name              string
		repository, owner int64
		want              bool
	}{
		{"a repository of acme, held whole by its id", 999, 10, true},
		{"acme/api by its ids", 501, 10, true},
		{"globex's, which no target serves", 777, 20, false},
	} {
		if got := resolved.SeesIDs(tc.repository, tc.owner); got != tc.want {
			t.Errorf("%s: SeesIDs = %v; want %v", tc.name, got, tc.want)
		}
	}
	if !resolved.Sees("acme/gone") {
		t.Error("a name GitHub could not answer for left the grant's names")
	}

	only := webauth.NewScope(nil, []string{"acme/api", "acme/gone"})
	r := g.resolve(t.Context(), "corp", only)
	if !r.SeesIDs(501, 10) || r.SeesIDs(502, 10) {
		t.Error("a repository grant resolved to more or less than its own ids")
	}

	// EACH NAME THROUGH ITS OWN OWNER'S TARGET, never another installation's answer for it.
	acme.repos["globex/x"] = billetgithub.VisibleRepository{FullName: "globex/x", ID: 777, OwnerID: 20}
	globex := namesReader{repos: map[string]billetgithub.VisibleRepository{
		"globex/x": {FullName: "globex/x", ID: 888, OwnerID: 20}}}
	two := newIssuerGrants([]server.Target{{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: acme},
		{Config: config.GitHubTarget{Name: "globex", Org: "globex"}, Provisioner: globex}}, slog.New(slog.DiscardHandler))
	x := two.resolve(t.Context(), "corp", webauth.NewScope(nil, []string{"globex/x"}))
	if !x.SeesIDs(888, 20) || x.SeesIDs(777, 20) {
		t.Error("globex/x was resolved through another target than globex's")
	}
}

// A REPOSITORY IS RESOLVED THROUGH ITS OWN TARGET'S INSTALLATION FIRST (#519): a target of that
// repository alone before one of its owner whole, whose installation may not hold it.
func TestARepositoryIsResolvedThroughItsOwnTargetFirst(t *testing.T) {
	t.Parallel()

	whole := namesReader{repos: map[string]billetgithub.VisibleRepository{
		"acme/private": {FullName: "acme/private", ID: 111, OwnerID: 10}}}
	own := namesReader{repos: map[string]billetgithub.VisibleRepository{
		"acme/private": {FullName: "acme/private", ID: 222, OwnerID: 10}}}
	g := newIssuerGrants([]server.Target{
		{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: whole},
		{Config: config.GitHubTarget{Name: "private", Repository: "acme/private"}, Provisioner: own},
	}, slog.New(slog.DiscardHandler))
	got := g.resolve(t.Context(), "corp", webauth.NewScope(nil, []string{"acme/private"}))
	if !got.SeesIDs(222, 10) || got.SeesIDs(111, 10) {
		t.Errorf("acme/private resolved to %v; want its own target's answer", got.RepositoryIDs())
	}
}

// A RESOLUTION THAT MOVES IS TOLD TO THE EDGE (#519): the loop's first pass publishes each route's grant
// and tells its notify of the route, so standing grants are rescoped then.
func TestAResolutionThatMovesIsToldToTheEdge(t *testing.T) {
	t.Parallel()

	acme := namesReader{repos: map[string]billetgithub.VisibleRepository{
		"acme/api": {FullName: "acme/api", ID: 501, OwnerID: 10}}}
	g := newIssuerGrants([]server.Target{{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: acme}},
		slog.New(slog.DiscardHandler))
	told := make(chan string, 1)
	g.notify = func(route string) { told <- route }

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go g.run(ctx, map[string]webauth.Scope{"corp": webauth.NewScope(nil, []string{"acme/api"})})
	select {
	case route := <-told:
		if route != "corp" {
			t.Errorf("told of %q; want corp", route)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a resolution that moved was never told")
	}
	if s, _ := g.Of("corp", webauth.NewScope(nil, []string{"acme/api"})); !s.SeesIDs(501, 10) {
		t.Error("the published resolution is not what Of answers")
	}
}

// EACH NAME'S ANSWER IS BELIEVED FOR ITS FRESHNESS FROM WHEN GITHUB GAVE IT (#519): the same answer again
// keeps the generation, another moves it, a lookup that fails keeps the last answer until it is stale,
// and a stale answer leaves the name without an id under a generation of its own.
func TestEachNamesAnswerIsBelievedWhileFresh(t *testing.T) {
	t.Parallel()

	acme := namesReader{repos: map[string]billetgithub.VisibleRepository{
		"acme/api": {FullName: "acme/api", ID: 501, OwnerID: 10}}}
	g := newIssuerGrants([]server.Target{{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: acme}},
		slog.New(slog.DiscardHandler))
	now := time.Now()
	g.now = func() time.Time { return now }
	grant := webauth.NewScope(nil, []string{"acme/api"})

	g.resolve(t.Context(), "corp", grant)
	first, gen := g.Of("corp", grant)
	g.resolve(t.Context(), "corp", grant)
	if _, again := g.Of("corp", grant); again != gen || !first.SeesIDs(501, 10) {
		t.Errorf("the same answer again = generation %d after %d", again, gen)
	}

	acme.repos["acme/api"] = billetgithub.VisibleRepository{FullName: "acme/api", ID: 777, OwnerID: 10}
	g.resolve(t.Context(), "corp", grant)
	moved, movedGen := g.Of("corp", grant)
	if movedGen == gen || !moved.SeesIDs(777, 10) || moved.SeesIDs(501, 10) {
		t.Errorf("another answer = %v under generation %d after %d; want the new id under a new one",
			moved.RepositoryIDs(), movedGen, gen)
	}

	// A LOOKUP THAT FAILS KEEPS THE LAST ANSWER, believed from when GitHub gave it.
	delete(acme.repos, "acme/api")
	now = now.Add(issuerGrantsFresh - time.Minute)
	g.resolve(t.Context(), "corp", grant)
	if kept, _ := g.Of("corp", grant); !kept.SeesIDs(777, 10) {
		t.Error("a lookup that failed dropped an answer still fresh")
	}
	now = now.Add(2 * time.Minute)
	g.resolve(t.Context(), "corp", grant)
	stale, staleGen := g.Of("corp", grant)
	if stale.SeesIDs(777, 10) || staleGen == movedGen {
		t.Errorf("a stale answer = %v under generation %d; want no id under a generation of its own",
			stale.RepositoryIDs(), staleGen)
	}
}

// TWO NAMES SWAPPING THEIR IDS IS ANOTHER RESOLUTION (#519): the sets of names and ids are the same, and
// what each name names is not.
func TestTwoNamesSwappingTheirIDsIsAnotherResolution(t *testing.T) {
	t.Parallel()

	acme := namesReader{repos: map[string]billetgithub.VisibleRepository{
		"acme/old": {FullName: "acme/old", ID: 501, OwnerID: 10}, "acme/new": {FullName: "acme/new", ID: 502, OwnerID: 10}}}
	g := newIssuerGrants([]server.Target{{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: acme}},
		slog.New(slog.DiscardHandler))
	grant := webauth.NewScope(nil, []string{"acme/old", "acme/new"})
	g.resolve(t.Context(), "corp", grant)
	_, before := g.Of("corp", grant)

	acme.repos["acme/old"] = billetgithub.VisibleRepository{FullName: "acme/old", ID: 502, OwnerID: 10}
	acme.repos["acme/new"] = billetgithub.VisibleRepository{FullName: "acme/new", ID: 501, OwnerID: 10}
	g.resolve(t.Context(), "corp", grant)
	if _, after := g.Of("corp", grant); after == before {
		t.Error("two names swapping their ids kept the generation")
	}
}

// AN ANSWER GONE STALE IS TOLD TO THE EDGE WITHOUT A LOOKUP (#519): tell sees the grant in effect change
// when its last answer expires, and tells the route once.
func TestAnAnswerGoneStaleIsToldToTheEdge(t *testing.T) {
	t.Parallel()

	acme := namesReader{repos: map[string]billetgithub.VisibleRepository{
		"acme/api": {FullName: "acme/api", ID: 501, OwnerID: 10}}}
	g := newIssuerGrants([]server.Target{{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: acme}},
		slog.New(slog.DiscardHandler))
	now := time.Now()
	g.now = func() time.Time { return now }
	var told []string
	g.notify = func(route string) { told = append(told, route) }
	grants := map[string]webauth.Scope{"corp": webauth.NewScope(nil, []string{"acme/api"})}

	g.resolve(t.Context(), "corp", grants["corp"])
	g.tell(grants)
	g.tell(grants)
	now = now.Add(issuerGrantsFresh + time.Second)
	g.tell(grants)
	if len(told) != 2 {
		t.Errorf("told %v; want the first resolution and its expiry, once each", told)
	}
}

// THE WATCHER TELLS AN EXPIRY WITHOUT A LOOKUP (#519): once the grant's answer goes stale, run tells the
// edge before its next lookup is due, and the grant it then holds has no id.
func TestTheWatcherTellsAnExpiryWithoutALookup(t *testing.T) {
	t.Parallel()

	acme := namesReader{repos: map[string]billetgithub.VisibleRepository{
		"acme/api": {FullName: "acme/api", ID: 501, OwnerID: 10}}}
	g := newIssuerGrants([]server.Target{{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: acme}},
		slog.New(slog.DiscardHandler))
	var mu sync.Mutex
	now := time.Now()
	g.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	g.watchEvery = 10 * time.Millisecond
	grant := webauth.NewScope(nil, []string{"acme/api"})
	told := make(chan bool, 16)
	g.notify = func(string) {
		s, _ := g.Of("corp", grant)
		told <- s.SeesIDs(501, 10)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go g.run(ctx, map[string]webauth.Scope{"corp": grant})
	wait := func(want bool) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case got := <-told:
				if got == want {
					return
				}
			case <-deadline:
				t.Fatalf("never told a grant that sees 501 %v", want)
			}
		}
	}
	wait(true)
	mu.Lock()
	now = now.Add(issuerGrantsFresh + time.Second)
	mu.Unlock()
	wait(false)
}

// EACH NAME'S ANSWER EXPIRES ON ITS OWN (#519): a name answered later keeps its answer when an earlier
// one's goes stale, and the earlier one is not refreshed by it.
func TestEachNamesAnswerExpiresOnItsOwn(t *testing.T) {
	t.Parallel()

	acme := namesReader{repos: map[string]billetgithub.VisibleRepository{
		"acme/api": {FullName: "acme/api", ID: 501, OwnerID: 10}}}
	g := newIssuerGrants([]server.Target{{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: acme}},
		slog.New(slog.DiscardHandler))
	now := time.Now()
	g.now = func() time.Time { return now }
	grant := webauth.NewScope(nil, []string{"acme/api", "acme/web"})

	g.resolve(t.Context(), "corp", grant)
	now = now.Add(10 * time.Minute)
	delete(acme.repos, "acme/api")
	acme.repos["acme/web"] = billetgithub.VisibleRepository{FullName: "acme/web", ID: 502, OwnerID: 10}
	g.resolve(t.Context(), "corp", grant)
	now = now.Add(6 * time.Minute)
	if s, _ := g.Of("corp", grant); s.SeesIDs(501, 10) || !s.SeesIDs(502, 10) {
		t.Errorf("after sixteen minutes = %v; want acme/api's answer stale and acme/web's fresh", s.RepositoryIDs())
	}
}

// AN OWNER CONTRADICTED BY ITS REPOSITORY'S ANSWER IS GRANTED WHOLE NO LONGER (#519): the owner's lookup
// fails, keeping its last answer, and a repository of it answers under another owner id, so the owner's
// every repository is granted no longer until GitHub answers for the owner again.
func TestAnOwnerContradictedByItsRepositorysAnswerIsGrantedWholeNoLonger(t *testing.T) {
	t.Parallel()

	acme := namesReader{owners: map[string]int64{"acme": 10}, repos: map[string]billetgithub.VisibleRepository{
		"acme/api": {FullName: "acme/api", ID: 501, OwnerID: 10}}}
	g := newIssuerGrants([]server.Target{{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: acme}},
		slog.New(slog.DiscardHandler))
	grant := webauth.NewScope([]string{"acme"}, []string{"acme/api"})
	if s := g.resolve(t.Context(), "corp", grant); !s.SeesIDs(999, 10) {
		t.Fatal("the owner whole was not granted")
	}

	delete(acme.owners, "acme")
	acme.repos["acme/api"] = billetgithub.VisibleRepository{FullName: "acme/api", ID: 777, OwnerID: 11}
	if s := g.resolve(t.Context(), "corp", grant); s.SeesIDs(999, 10) || !s.SeesIDs(777, 11) {
		t.Errorf("after the repository answered under owner 11 = owners %v repositories %v; want owner 10 whole "+
			"no longer", s.OwnerIDs(), s.RepositoryIDs())
	}
}

// A CONTRADICTED OWNER'S EVERY BINDING GOES, ON EVERY ROUTE (#519): acme/api answering under owner 11
// drops acme/web's answer under owner 10 though acme/web's own lookup failed, and another issuer's answers
// under owner 10 too.
func TestAContradictedOwnersEveryBindingGoesOnEveryRoute(t *testing.T) {
	t.Parallel()

	acme := namesReader{repos: map[string]billetgithub.VisibleRepository{
		"acme/api": {FullName: "acme/api", ID: 501, OwnerID: 10}, "acme/web": {FullName: "acme/web", ID: 502, OwnerID: 10}}}
	g := newIssuerGrants([]server.Target{{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: acme}},
		slog.New(slog.DiscardHandler))
	grant := webauth.NewScope(nil, []string{"acme/api", "acme/web"})
	other := webauth.NewScope(nil, []string{"acme/web"})
	g.resolve(t.Context(), "corp", grant)
	g.resolve(t.Context(), "partner", other)

	delete(acme.repos, "acme/web")
	acme.repos["acme/api"] = billetgithub.VisibleRepository{FullName: "acme/api", ID: 777, OwnerID: 11}
	g.resolve(t.Context(), "corp", grant)
	if s, _ := g.Of("corp", grant); s.SeesIDs(502, 10) || !s.SeesIDs(777, 11) {
		t.Errorf("corp after acme/api answered under owner 11 = %v; want acme/web's owner-10 answer gone",
			s.RepositoryIDs())
	}
	if s, _ := g.Of("partner", other); s.SeesIDs(502, 10) {
		t.Errorf("another issuer kept acme/web under owner 10: %v", s.RepositoryIDs())
	}
}

// A REPOSITORY'S ANSWER DROPS EVERY BINDING IT CONTRADICTS, BY NAME OR BY ID (#519): acme/api answering
// as repository 777 drops another route's acme/api as 501; and new-org/api answering under owner 10
// drops an old-org owner whole as 10, since GitHub gives each id one name now.
func TestARepositorysAnswerDropsEveryBindingItContradicts(t *testing.T) {
	t.Parallel()

	acme := namesReader{owners: map[string]int64{"old-org": 10}, repos: map[string]billetgithub.VisibleRepository{
		"acme/api": {FullName: "acme/api", ID: 501, OwnerID: 20}}}
	g := newIssuerGrants([]server.Target{{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: acme},
		{Config: config.GitHubTarget{Name: "old", Org: "old-org"}, Provisioner: acme},
		{Config: config.GitHubTarget{Name: "new", Org: "new-org"}, Provisioner: acme}}, slog.New(slog.DiscardHandler))
	api := webauth.NewScope(nil, []string{"acme/api"})
	old := webauth.NewScope([]string{"old-org"}, nil)
	g.resolve(t.Context(), "partner", api)
	g.resolve(t.Context(), "legacy", old)

	acme.repos["acme/api"] = billetgithub.VisibleRepository{FullName: "acme/api", ID: 777, OwnerID: 20}
	acme.repos["new-org/api"] = billetgithub.VisibleRepository{FullName: "new-org/api", ID: 900, OwnerID: 10}
	g.resolve(t.Context(), "corp", webauth.NewScope(nil, []string{"acme/api", "new-org/api"}))

	if s, _ := g.Of("partner", api); s.SeesIDs(501, 20) {
		t.Error("another route kept acme/api as repository 501 after GitHub answered it as 777")
	}
	if s, _ := g.Of("legacy", old); s.SeesIDs(999, 10) {
		t.Error("an old-org owner whole as account 10 was kept after new-org answered as account 10")
	}
}

// A RENAMED REPOSITORY'S OLD NAME IS BELIEVED NO LONGER (#519): acme/old held as repository 501 on one
// route goes once acme/new answers as 501, and old-org/web held under owner 10 goes once new-org/api
// answers under owner 10, since GitHub gives each id one name now.
func TestARenamedRepositorysOldNameIsBelievedNoLonger(t *testing.T) {
	t.Parallel()

	acme := namesReader{repos: map[string]billetgithub.VisibleRepository{
		"acme/old":    {FullName: "acme/old", ID: 501, OwnerID: 20},
		"old-org/web": {FullName: "old-org/web", ID: 600, OwnerID: 10}}}
	g := newIssuerGrants([]server.Target{{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: acme},
		{Config: config.GitHubTarget{Name: "old", Org: "old-org"}, Provisioner: acme},
		{Config: config.GitHubTarget{Name: "new", Org: "new-org"}, Provisioner: acme}}, slog.New(slog.DiscardHandler))
	legacy := webauth.NewScope(nil, []string{"acme/old", "old-org/web"})
	g.resolve(t.Context(), "legacy", legacy)

	acme.repos["acme/new"] = billetgithub.VisibleRepository{FullName: "acme/new", ID: 501, OwnerID: 20}
	g.resolve(t.Context(), "corp", webauth.NewScope(nil, []string{"acme/new"}))
	if s, _ := g.Of("legacy", legacy); s.SeesIDs(501, 20) {
		t.Error("acme/old was kept as repository 501 after acme/new answered as 501")
	}
	acme.repos["new-org/api"] = billetgithub.VisibleRepository{FullName: "new-org/api", ID: 900, OwnerID: 10}
	g.resolve(t.Context(), "corp", webauth.NewScope(nil, []string{"new-org/api"}))
	if s, _ := g.Of("legacy", legacy); s.SeesIDs(600, 10) {
		t.Error("old-org/web was kept under owner 10 after new-org answered as owner 10")
	}
}

// A REPOSITORY'S OWNER ID MOVING MOVES ITS GRANT'S GENERATION (#519): the same name and repository id under
// another owner id is another binding, told as one.
func TestARepositorysOwnerIDMovingMovesItsGrantsGeneration(t *testing.T) {
	t.Parallel()

	acme := namesReader{repos: map[string]billetgithub.VisibleRepository{
		"acme/api": {FullName: "acme/api", ID: 501, OwnerID: 10}}}
	g := newIssuerGrants([]server.Target{{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: acme}},
		slog.New(slog.DiscardHandler))
	grant := webauth.NewScope(nil, []string{"acme/api"})
	g.resolve(t.Context(), "corp", grant)
	_, before := g.Of("corp", grant)

	acme.repos["acme/api"] = billetgithub.VisibleRepository{FullName: "acme/api", ID: 501, OwnerID: 11}
	g.resolve(t.Context(), "corp", grant)
	if _, after := g.Of("corp", grant); after == before {
		t.Errorf("acme/api's owner id moved from 10 to 11 and the generation stayed %d", before)
	}
}

// AN ISSUER'S NAMES ARE NOT LOOKED UP WITHIN THE RESERVE (#519): an installation down to the reserve
// scheduling needs is asked nothing, and its last answers are kept until stale.
func TestAnIssuersNamesAreNotLookedUpWithinTheReserve(t *testing.T) {
	t.Parallel()

	acme := &budgetedNames{namesReader: namesReader{owners: map[string]int64{"acme": 10},
		repos: map[string]billetgithub.VisibleRepository{"acme/api": {FullName: "acme/api", ID: 501, OwnerID: 10}}},
		remaining: 4000}
	g := newIssuerGrants([]server.Target{{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: acme}},
		slog.New(slog.DiscardHandler))
	grant := webauth.NewScope([]string{"acme"}, []string{"acme/api"})
	if s := g.resolve(t.Context(), "corp", grant); !s.SeesIDs(501, 10) {
		t.Fatal("the names were not resolved with budget to spare")
	}
	asked := acme.asked.Load()

	acme.remaining = 100
	if s := g.resolve(t.Context(), "corp", grant); !s.SeesIDs(501, 10) {
		t.Error("the last answers were dropped while the installation was down to its reserve")
	}
	if n := acme.asked.Load(); n != asked {
		t.Errorf("%d lookups were asked with the installation down to its reserve; want none", n-asked)
	}
}

// budgetedNames is a namesReader with an installation budget, counting its lookups.
type budgetedNames struct {
	namesReader
	remaining int64
	asked     atomic.Int32
}

func (b *budgetedNames) RESTHeadroom() (int64, int64, time.Time, bool) {
	return b.remaining, 5000, time.Now().Add(time.Hour), true
}

func (b *budgetedNames) OwnerIdentity(ctx context.Context, login string) (int64, error) {
	b.asked.Add(1)

	return b.namesReader.OwnerIdentity(ctx, login)
}

func (b *budgetedNames) RepositoryIdentity(ctx context.Context, owner, name string,
) (billetgithub.VisibleRepository, error) {
	b.asked.Add(1)

	return b.namesReader.RepositoryIdentity(ctx, owner, name)
}

// AN INSTALLATION'S RESERVE IS SEEN BY ANY OF ITS TARGETS (#519): the target an issuer's name is looked up
// through saw budget to spare, and a sibling target on the same installation saw it down to its reserve,
// so nothing is asked.
func TestAnInstallationsReserveIsSeenByAnyOfItsTargets(t *testing.T) {
	t.Parallel()

	asked := &budgetedNames{namesReader: namesReader{repos: map[string]billetgithub.VisibleRepository{
		"acme/api": {FullName: "acme/api", ID: 501, OwnerID: 10}}}, remaining: 4000}
	sibling := &budgetedNames{remaining: 100}
	g := newIssuerGrants([]server.Target{
		{Config: config.GitHubTarget{Name: "acme", Org: "acme", InstallationID: 7}, Provisioner: asked},
		{Config: config.GitHubTarget{Name: "other", Org: "other", InstallationID: 7}, Provisioner: sibling}},
		slog.New(slog.DiscardHandler))
	g.resolve(t.Context(), "corp", webauth.NewScope(nil, []string{"acme/api"}))
	if n := asked.asked.Load(); n != 0 {
		t.Errorf("%d lookups were asked of an installation a sibling target saw down to its reserve", n)
	}
}
