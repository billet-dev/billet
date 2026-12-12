package app

import (
	"context"
	"errors"
	"log/slog"
	"testing"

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
	if before := g.Of("corp", grant); before.SeesIDs(501, 10) || before.SeesIDs(999, 10) {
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
