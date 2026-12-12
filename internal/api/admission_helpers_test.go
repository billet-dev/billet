package api_test

import (
	"hash/fnv"
	"strings"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/webauth"
)

// testID is the GitHub id a test gives a name: fixed for the name, positive, and another for any other
// name, so a test's scope and its rows agree on who is who.
func testID(name string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.ToLower(name)))

	return int64(h.Sum64()>>2) + 1
}

// idsOf is the ids a test's job of repo is proved by, zero for a name that is not owner/name.
func idsOf(repo string) alloc.RepositoryIDs {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" {
		return alloc.RepositoryIDs{}
	}

	return alloc.RepositoryIDs{RepositoryID: testID(repo), OwnerID: testID(owner)}
}

// provedJob is a test's job of repo as a reader is admitted to it: proved by its ids.
func provedJob(repo string) alloc.JobRepository {
	return alloc.JobRepository{Name: repo, IDs: idsOf(repo)}
}

// testScope is a scope of owners seen whole and repositories, each by its name and the ids idsOf gives
// it, as a sign-in reads them from GitHub.
func testScope(owners, repos []string) webauth.Scope {
	os := make([]webauth.Owner, 0, len(owners))
	for _, o := range owners {
		os = append(os, webauth.Owner{Name: o, ID: testID(o)})
	}
	rs := make([]webauth.Repository, 0, len(repos))
	for _, r := range repos {
		ids := idsOf(r)
		rs = append(rs, webauth.Repository{Name: r, ID: ids.RepositoryID, OwnerID: ids.OwnerID})
	}

	return webauth.NewScopeOf(os, rs)
}
