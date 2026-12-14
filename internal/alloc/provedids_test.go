package alloc

import (
	"testing"
	"time"
)

// WHAT A ROW IS ADMITTED BY IS THE SAME RULE IN SQL AS IN GO (#519): every case of provedIDs' rule seeded
// once, and the list, the facts and the counts each read every row's admission as the job's own record
// reads it.
func TestARowsAdmissionIsTheSameInEveryRead(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	cases := map[string]string{
		"proved":           `UPDATE job_history SET repository_id = 501, owner_id = 10, repository_run_id = 31 WHERE lease_id = 'proved'`,
		"run-moved":        `UPDATE job_history SET repository_id = 501, owner_id = 10, repository_run_id = 30 WHERE lease_id = 'run-moved'`,
		"no-repository-id": `UPDATE job_history SET repository_id = 0, owner_id = 10, repository_run_id = 31 WHERE lease_id = 'no-repository-id'`,
		"no-owner-id":      `UPDATE job_history SET repository_id = 501, owner_id = 0, repository_run_id = 31 WHERE lease_id = 'no-owner-id'`,
		"no-run":           `UPDATE job_history SET github_run_id = 0, repository_id = 501, owner_id = 10, repository_run_id = 0 WHERE lease_id = 'no-run'`,
		"never-read":       `UPDATE job_history SET repository_id = 0 WHERE lease_id = 'never-read'`,
	}
	var stmts []string
	for lease, stmt := range cases {
		seedRerunRow(t, a, rerunRow{lease: lease, githubRunID: 31})
		stmts = append(stmts, stmt)
	}
	exec(t, a, stmts...)

	want := map[string]JobRepository{}
	for lease := range cases {
		rec, err := a.Job(t.Context(), lease)
		if err != nil {
			t.Fatal(err)
		}
		want[lease] = rec.Repository()
	}
	if want["proved"].IDs != (RepositoryIDs{RepositoryID: 501, OwnerID: 10}) {
		t.Fatalf("the proved row's own record is admitted by %+v; want GitHub's ids", want["proved"])
	}
	for lease, w := range want {
		if lease != "proved" && w.IDs != (RepositoryIDs{}) {
			t.Errorf("%s's own record is admitted by %+v; want no ids", lease, w)
		}
	}

	since, until := time.Now().Add(-48*time.Hour), time.Now().Add(time.Hour)
	listed, err := a.ListJobs(t.Context(), JobFilter{Since: since, Until: until}, JobCursor{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	facts, _, err := a.JobFacts(t.Context(), since, until)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]map[string]JobRepository{"list": {}, "facts": {}}
	for _, r := range listed {
		got["list"][r.LeaseID] = r.Admission
	}
	for _, f := range facts {
		got["facts"][f.LeaseID] = f.Admission
	}
	for read, rows := range got {
		for lease, w := range want {
			if rows[lease] != w {
				t.Errorf("%s reads %s's admission as %+v; want %+v, as its record reads it", read, lease, rows[lease], w)
			}
		}
	}

	// THE COUNTS: one group of the proved row's ids, and every other row in the group of the name alone.
	counts, _, err := a.CountJobStates(t.Context(), since, until)
	if err != nil {
		t.Fatal(err)
	}
	var proved, named int64
	for _, c := range counts {
		switch c.Admission.IDs {
		case RepositoryIDs{RepositoryID: 501, OwnerID: 10}:
			proved += c.Jobs
		case RepositoryIDs{}:
			named += c.Jobs
		default:
			t.Errorf("a count is admitted by %+v; want the proved row's ids or none", c.Admission)
		}
	}
	if proved != 1 || named != int64(len(cases)-1) {
		t.Errorf("counted %d proved and %d not; want 1 and %d", proved, named, len(cases)-1)
	}
}
