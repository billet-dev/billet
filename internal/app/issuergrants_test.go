package app

import (
	"context"
	"errors"
	"log/slog"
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

// A RESOLUTION'S GENERATION MOVES WHEN WHAT IT RESOLVED TO DOES, AND A STALE ONE IS BELIEVED NO LONGER
// (#519): the same answer again keeps the generation, another moves it, and past its freshness the
// grant is its names alone under a generation of its own.
func TestAnIssuersResolutionIsBelievedWhileFresh(t *testing.T) {
	t.Parallel()

	g := newIssuerGrants(nil, slog.New(slog.DiscardHandler))
	now := time.Now()
	g.now = func() time.Time { return now }
	names := webauth.NewScope(nil, []string{"acme/api"})
	first := webauth.NewScopeOf(nil, []webauth.Repository{{Name: "acme/api", ID: 501, OwnerID: 10}})

	g.publish("corp", first)
	_, gen := g.Of("corp", names)
	g.publish("corp", first)
	if _, again := g.Of("corp", names); again != gen {
		t.Errorf("the same resolution again moved the generation %d to %d", gen, again)
	}
	g.publish("corp", webauth.NewScopeOf(nil, []webauth.Repository{{Name: "acme/api", ID: 777, OwnerID: 10}}))
	got, moved := g.Of("corp", names)
	if moved == gen || !got.SeesIDs(777, 10) || got.SeesIDs(501, 10) {
		t.Errorf("another resolution = %v, generation %d after %d; want the new id under a new generation",
			got.RepositoryIDs(), moved, gen)
	}

	now = now.Add(issuerGrantsFresh + time.Second)
	stale, staleGen := g.Of("corp", names)
	if stale.SeesIDs(777, 10) || staleGen == moved {
		t.Errorf("a stale resolution = %v, generation %d; want the names alone under a generation of its own",
			stale.RepositoryIDs(), staleGen)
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

// TWO NAMES SWAPPING THEIR IDS IS ANOTHER RESOLUTION (#519): the sets of names and ids are the same, and
// what each name names is not.
func TestTwoNamesSwappingTheirIDsIsAnotherResolution(t *testing.T) {
	t.Parallel()

	g := newIssuerGrants(nil, slog.New(slog.DiscardHandler))
	g.publish("corp", webauth.NewScopeOf(nil, []webauth.Repository{{Name: "acme/old", ID: 501, OwnerID: 10},
		{Name: "acme/new", ID: 502, OwnerID: 10}}))
	if !g.publish("corp", webauth.NewScopeOf(nil, []webauth.Repository{{Name: "acme/old", ID: 502, OwnerID: 10},
		{Name: "acme/new", ID: 501, OwnerID: 10}})) {
		t.Error("two names swapping their ids kept the generation")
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
	if s, _ := g.Of("corp", webauth.Scope{}); !s.SeesIDs(501, 10) {
		t.Error("the published resolution is not what Of answers")
	}
}
