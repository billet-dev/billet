package alloc

import (
	"database/sql"
	"slices"
	"testing"
	"time"
)

// scopedHistory writes one started job a repository, each a minute apart, newest last.
func scopedHistory(t *testing.T, a *Allocator, base time.Time, repos ...string) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		for i, repo := range repos {
			started := base.Add(time.Duration(i) * time.Minute)
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO job_history
				(lease_id, tier, repo, workflow_ref, job_name, run_id, github_run_id, run_attempt, result,
				 result_at, disruption, queued_at, started_at, github_queued_at, vcpu, memory,
				 price_micros_per_hour)
				VALUES ($1, 'small', $2, '', 'test', 5, 6, 1, 'succeeded', $3, '', $4, $4, $4, 2, 8, 0)`,
				"lease-"+repo+"-"+started.Format("1504"), repo, ts(started.Add(time.Second)),
				ts(started)); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("write the rows: %v", err)
	}
}

func reposOf(facts []JobFact) []string {
	var out []string
	for i := range facts {
		out = append(out, facts[i].Repo)
	}

	return out
}

// A SCOPED READ IS THE JOBS OF A PERSON'S OWNERS AND REPOSITORIES ALONE (#519): an owner's every
// repository and a repository whole, without case, a name holding the owner's as its start but
// not its owner left out, newest first, each job once however it is in scope.
func TestAScopedReadIsTheJobsOfItsScopeAlone(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 << 30}, nil)
	base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	scopedHistory(t, a, base, "acme/api", "Acme/Web", "acmesecret/x", "globex/one", "globex/one-two", "initech/z",
		"acme/", "acme/a/b")

	facts, partial, err := a.ScopedJobFacts(t.Context(), base.Add(-time.Hour), base.Add(time.Hour),
		ReadScope{Owners: []string{"ACME"}, Repos: []string{"globex/one", "acme/api"}})
	if err != nil {
		t.Fatalf("ScopedJobFacts: %v", err)
	}
	if want := []string{"globex/one", "Acme/Web", "acme/api"}; partial || !slices.Equal(reposOf(facts), want) {
		t.Errorf("read %v (partial %t); want %v, newest first, each once", reposOf(facts), partial, want)
	}

	none, partial, err := a.ScopedJobFacts(t.Context(), base.Add(-time.Hour), base.Add(time.Hour), ReadScope{})
	if err != nil || partial || len(none) != 0 {
		t.Errorf("an empty scope read %v, %t, %v; want nothing", reposOf(none), partial, err)
	}

	counts, partial, err := a.ScopedJobStateCounts(t.Context(), base.Add(-time.Hour), base.Add(time.Hour),
		ReadScope{Repos: []string{"GLOBEX/ONE"}})
	if err != nil || partial || len(counts) != 1 || counts[0].Repo != "globex/one" || counts[0].Jobs != 1 {
		t.Errorf("counts %+v, %t, %v; want globex/one's one job", counts, partial, err)
	}
}

// A SCOPED READ IS PARTIAL ONLY WHEN THE PERSON'S OWN JOBS PASS THE BOUND, its oldest left out.
func TestAScopedReadIsPartialOnlyPastItsOwnBound(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 << 30}, nil)
	base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	scopedHistory(t, a, base, "acme/api", "acme/api", "acme/api", "globex/one", "globex/one", "globex/one")

	facts, partial, err := a.scopedJobFacts(t.Context(), base.Add(-time.Hour), base.Add(time.Hour),
		ReadScope{Owners: []string{"acme"}}, 3)
	if err != nil || partial || len(facts) != 3 {
		t.Errorf("acme's three jobs at a bound of three: %d, partial %t, %v; want three, whole", len(facts), partial, err)
	}

	facts, partial, err = a.scopedJobFacts(t.Context(), base.Add(-time.Hour), base.Add(time.Hour),
		ReadScope{Owners: []string{"acme"}}, 2)
	if err != nil || !partial || len(facts) != 2 || !facts[0].StartedAt.Equal(base.Add(2*time.Minute)) {
		t.Errorf("acme's three jobs at a bound of two: %d, partial %t, %v; want the newest two, partial",
			len(facts), partial, err)
	}

	facts, partial, err = a.scopedJobFacts(t.Context(), base.Add(-time.Hour), base.Add(time.Hour),
		ReadScope{Owners: []string{"acme", "globex"}}, 4)
	if err != nil || !partial || len(facts) != 4 {
		t.Errorf("six jobs in scope at a bound of four: %d, partial %t, %v; want four, partial", len(facts), partial, err)
	}
}

// ONE BOUND ACROSS A SCOPE, however its entries split it: the newest jobs of every entry kept,
// each lease named, and the counts grouped after the bound.
func TestAScopedReadHoldsOneBoundAcrossItsEntries(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 << 30}, nil)
	base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	scopedHistory(t, a, base, "acme/api", "globex/one", "acme/api", "globex/one")

	facts, partial, err := a.scopedJobFacts(t.Context(), base.Add(-time.Hour), base.Add(time.Hour),
		ReadScope{Repos: []string{"acme/api", "globex/one"}}, 3)
	var leases []string
	for i := range facts {
		leases = append(leases, facts[i].LeaseID)
	}
	want := []string{"lease-globex/one-1203", "lease-acme/api-1202", "lease-globex/one-1201"}
	if err != nil || !partial || !slices.Equal(leases, want) {
		t.Errorf("two repositories' four jobs at a bound of three: %v, partial %t, %v; want %v, partial",
			leases, partial, err, want)
	}

	counts, partial, err := a.scopedJobStateCounts(t.Context(), base.Add(-time.Hour), base.Add(time.Hour),
		ReadScope{Repos: []string{"acme/api", "globex/one"}}, 3)
	var total int64
	for _, c := range counts {
		total += c.Jobs
	}
	if err != nil || !partial || total != 3 || len(counts) != 2 {
		t.Errorf("counts %+v, partial %t, %v; want three jobs in two groups, partial", counts, partial, err)
	}
}

// A SCOPED READ BY GITHUB'S IDS FINDS A RENAMED REPOSITORY'S JOBS UNDER ITS OLD NAME (#519): a job
// recorded as acme/old, proved to repository 501 of owner 10, is read for a scope naming acme/new by
// that id, and for one holding owner 10 whole, once however many entries reach it; a job of another
// repository that took the old name since is not.
func TestAScopedReadByIDsFindsARenamedRepositorysJobs(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 << 30}, nil)
	base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	scopedHistory(t, a, base, "acme/old", "acme/new", "acme/old")
	exec(t, a,
		`UPDATE job_history SET repository_id = 501, owner_id = 10, repository_run_id = 6
		  WHERE repo = 'acme/old' AND started_at = '`+ts(base)+`'`,
		`UPDATE job_history SET repository_id = 501, owner_id = 10, repository_run_id = 6 WHERE repo = 'acme/new'`,
		// THE NAME'S LATER HOLDER, another repository.
		`UPDATE job_history SET repository_id = 777, owner_id = 10, repository_run_id = 6
		  WHERE repo = 'acme/old' AND started_at = '`+ts(base.Add(2*time.Minute))+`'`)

	for name, scope := range map[string]ReadScope{
		"the repository by its id and its new name": {Repos: []string{"acme/new"}, RepositoryIDs: []int64{501}},
		"its owner by id": {OwnerIDs: []int64{10}},
	} {
		facts, partial, err := a.ScopedJobFacts(t.Context(), base.Add(-time.Hour), base.Add(time.Hour), scope)
		if err != nil || partial {
			t.Fatalf("%s: %v, partial %v", name, err, partial)
		}
		var ids []RepositoryIDs
		for _, f := range facts {
			ids = append(ids, f.Admission.IDs)
		}
		count := 0
		for _, id := range ids {
			if id.RepositoryID == 501 {
				count++
			}
		}
		if count != 2 {
			t.Errorf("%s: read %d of repository 501's jobs (%v); want both, its old name's and its new's, once each",
				name, count, ids)
		}
	}

	counts, _, err := a.ScopedJobStateCounts(t.Context(), base.Add(-time.Hour), base.Add(time.Hour),
		ReadScope{RepositoryIDs: []int64{501}})
	if err != nil {
		t.Fatal(err)
	}
	var jobs int64
	for _, c := range counts {
		if c.Admission.IDs.RepositoryID != 501 {
			t.Errorf("a count of repository 501's read has %+v", c.Admission)
		}
		jobs += c.Jobs
	}
	if jobs != 2 {
		t.Errorf("counted %d of repository 501's jobs; want 2", jobs)
	}
}

// A JOB A READ'S READER IS NOT SHOWN TAKES NO PLACE UNDER ITS BOUND (#519): a read by name finds only
// jobs never proved, so a name's proved jobs, whichever repository they are of, are not read by it; and
// a read by id finds only jobs proved for their runs, so a job whose run moved since its proof is not.
func TestAScopedReadReadsOnlyWhatItsReaderMayBeShown(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 << 30}, nil)
	base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	scopedHistory(t, a, base, "acme/api", "acme/api", "acme/api")
	exec(t, a,
		// THE NEWEST PROVED, THE MIDDLE ONE'S RUN MOVED SINCE ITS PROOF, THE OLDEST NEVER PROVED.
		`UPDATE job_history SET repository_id = 501, owner_id = 10, repository_run_id = 6
		  WHERE started_at = '`+ts(base.Add(2*time.Minute))+`'`,
		`UPDATE job_history SET repository_id = 501, owner_id = 10, repository_run_id = 5
		  WHERE started_at = '`+ts(base.Add(time.Minute))+`'`)

	byName, _, err := a.ScopedJobFacts(t.Context(), base.Add(-time.Hour), base.Add(time.Hour),
		ReadScope{Repos: []string{"acme/api"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range byName {
		if f.Admission.IDs != (RepositoryIDs{}) {
			t.Errorf("a read by name found a proved job, %+v", f.Admission)
		}
	}
	if len(byName) != 2 {
		t.Errorf("a read by name found %d jobs; want the two not proved for their runs", len(byName))
	}

	byID, _, err := a.ScopedJobFacts(t.Context(), base.Add(-time.Hour), base.Add(time.Hour),
		ReadScope{RepositoryIDs: []int64{501}})
	if err != nil {
		t.Fatal(err)
	}
	if len(byID) != 1 || byID[0].Admission.IDs.RepositoryID != 501 {
		t.Errorf("a read by id found %+v; want the one job proved for its run", byID)
	}
	counted, _, err := a.ScopedJobStateCounts(t.Context(), base.Add(-time.Hour), base.Add(time.Hour),
		ReadScope{RepositoryIDs: []int64{501}})
	if err != nil {
		t.Fatal(err)
	}
	if len(counted) != 1 || counted[0].Jobs != 1 {
		t.Errorf("a count by id counted %+v; want the one job proved for its run", counted)
	}
}
