package alloc

import (
	"database/sql"
	"testing"
)

// A RUN'S JOBS ARE THE ONES THAT STARTED IN IT (#519): a pooled runner given another run's job is that
// run's, never the one it was launched for, a job still waiting or whose launch failed is in no run,
// oldest assignment first, and a read holds at most what it is asked.
func TestARunsJobsAreTheOnesThatStartedInIt(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	seedRerunRow(t, a, rerunRow{lease: "z-started", githubRunID: 31})
	seedRerunRow(t, a, rerunRow{lease: "y-started", githubRunID: 31})
	seedRerunRow(t, a, rerunRow{lease: "b-waiting", githubRunID: 99})
	seedRerunRow(t, a, rerunRow{lease: "c-moved", githubRunID: 32})
	seedRerunRow(t, a, rerunRow{lease: "d-failed-launch", githubRunID: 31})
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		// Z WAS ASSIGNED FIRST. B HAS NOT STARTED: no run recorded, its assigned one 31. C WAS LAUNCHED FOR 31
		// and given 32's job.
		for _, stmt := range []string{
			`UPDATE job_history SET queued_at = '2026-12-01T00:00:00.000000000Z' WHERE lease_id = 'z-started'`,
			`UPDATE job_history SET queued_at = '2026-12-01T00:00:01.000000000Z' WHERE lease_id = 'y-started'`,
			`UPDATE job_history SET github_run_id = 0, run_id = 31, started_at = NULL WHERE lease_id = 'b-waiting'`,
			`UPDATE job_history SET run_id = 31 WHERE lease_id = 'c-moved'`,
			// D'S LAUNCH FAILED: its assigned run written as the one it started in, and no start.
			`UPDATE job_history SET started_at = NULL WHERE lease_id = 'd-failed-launch'`,
		} {
			if _, err := tx.ExecContext(t.Context(), stmt); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	jobs, err := a.ListRunJobs(t.Context(), 31, 10)
	if err != nil {
		t.Fatal(err)
	}
	var leases []string
	for _, j := range jobs {
		leases = append(leases, j.LeaseID)
	}
	if len(leases) != 2 || leases[0] != "z-started" || leases[1] != "y-started" {
		t.Errorf("run 31's jobs = %v; want the two that started in it, oldest assignment first", leases)
	}
	if moved, err := a.ListRunJobs(t.Context(), 32, 10); err != nil || len(moved) != 1 || moved[0].LeaseID != "c-moved" {
		t.Errorf("run 32's jobs = %v, %v; want the pooled runner given its job", moved, err)
	}
	if one, err := a.ListRunJobs(t.Context(), 31, 1); err != nil || len(one) != 1 || one[0].LeaseID != "z-started" {
		t.Errorf("a read of one = %v, %v; want the oldest alone", one, err)
	}
	// EACH ROW CARRIES WHAT IT IS ADMITTED BY (#519): its name alone until its run is proved, and then
	// GitHub's ids for it.
	for _, j := range jobs {
		if j.Admission != (JobRepository{Name: "acme/api"}) {
			t.Errorf("%s before its run's proof is admitted by %+v; want its name alone", j.LeaseID, j.Admission)
		}
	}
	if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 31, 1428, 3456, RunPullRequests{}); err != nil {
		t.Fatal(err)
	}
	proved, err := a.ListRunJobs(t.Context(), 31, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range proved {
		if j.Admission.IDs != (RepositoryIDs{RepositoryID: 1428, OwnerID: 3456}) {
			t.Errorf("%s after its run's proof is admitted by %+v; want GitHub's ids", j.LeaseID, j.Admission)
		}
	}
	if _, err := a.ListRunJobs(t.Context(), 0, 10); err == nil {
		t.Error("run 0 was read; want it refused, since GitHub numbers no run 0")
	}
}
