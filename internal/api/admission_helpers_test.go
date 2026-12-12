package api_test

import (
	"hash/fnv"
	"strings"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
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

// unproved is a row's admission a test leaves not proved: its name, no ids.
func unproved(repo string) alloc.JobRepository { return alloc.JobRepository{Name: repo} }

// provedRows, provedFacts, provedCounts and provedReport are a fake's rows as the ledger reads them,
// each proved by idsOf its repository where its test set no admission of its own.
func provedRows(rows []alloc.JobSummary) []alloc.JobSummary {
	for i := range rows {
		if rows[i].Admission == (alloc.JobRepository{}) {
			rows[i].Admission = provedJob(rows[i].Repo)
		}
	}

	return rows
}

func provedFacts(facts []alloc.JobFact) []alloc.JobFact {
	for i := range facts {
		if facts[i].Admission == (alloc.JobRepository{}) {
			facts[i].Admission = provedJob(facts[i].Repo)
		}
	}

	return facts
}

func provedCounts(counts []alloc.JobStateCount) []alloc.JobStateCount {
	for i := range counts {
		if counts[i].Admission == (alloc.JobRepository{}) {
			counts[i].Admission = provedJob(counts[i].Repo)
		}
	}

	return counts
}

func provedReport(r api.RightsizeReport) api.RightsizeReport {
	jobs := make([]api.RightsizeJob, len(r.Jobs))
	copy(jobs, r.Jobs)
	for i := range jobs {
		if jobs[i].Admission == (alloc.JobRepository{}) {
			jobs[i].Admission = provedJob(jobs[i].Repository)
		}
	}
	r.Jobs = jobs

	return r
}
