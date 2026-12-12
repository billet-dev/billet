package alloc

import (
	"database/sql"
	"slices"
	"testing"
)

// A RUN'S JOBS ARE THE ONES THAT STARTED IN IT (#519), and a job still waiting is its assigned run's: a
// pooled runner given another run's job is that run's, never the one it was launched for, oldest
// assignment first, and a run of more jobs than one read answers says so.
func TestARunsJobsAreTheOnesThatStartedInIt(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	seedRerunRow(t, a, rerunRow{lease: "a-started", githubRunID: 31})
	seedRerunRow(t, a, rerunRow{lease: "b-waiting", githubRunID: 99})
	seedRerunRow(t, a, rerunRow{lease: "c-moved", githubRunID: 32})
	seedRerunRow(t, a, rerunRow{lease: "d-other", githubRunID: 33})
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		// B HAS NOT STARTED: no run recorded, its assigned one 31. C WAS LAUNCHED FOR 31 and given 32's job.
		if _, err := tx.ExecContext(t.Context(), `UPDATE job_history SET github_run_id = 0, run_id = 31 WHERE lease_id = 'b-waiting'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), `UPDATE job_history SET run_id = 31 WHERE lease_id = 'c-moved'`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	jobs, partial, err := a.ListRunJobs(t.Context(), 31)
	if err != nil || partial {
		t.Fatalf("ListRunJobs = %v, partial %v", err, partial)
	}
	var leases []string
	for _, j := range jobs {
		leases = append(leases, j.LeaseID)
	}
	slices.Sort(leases)
	if !slices.Equal(leases, []string{"a-started", "b-waiting"}) {
		t.Errorf("run 31's jobs = %v; want the one that started in it and the one still waiting for it", leases)
	}
	if moved, _, err := a.ListRunJobs(t.Context(), 32); err != nil || len(moved) != 1 || moved[0].LeaseID != "c-moved" {
		t.Errorf("run 32's jobs = %v, %v; want the pooled runner given its job", moved, err)
	}
	if _, _, err := a.ListRunJobs(t.Context(), 0); err == nil {
		t.Error("run 0 was read; want it refused, since GitHub numbers no run 0")
	}
}
