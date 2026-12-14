package alloc

import (
	"database/sql"
	"slices"
	"testing"
	"time"
)

// A WINDOW'S JOBS ARE COUNTED BY REPOSITORY, TIER, RESULT AND WHETHER A LEASE'S END AND A
// START ARE RECORDED, every repository's, over the jobs assigned in it; a job assigned
// outside the window is not counted, and a window with more jobs than one count reads says
// so.
func TestAWindowsJobsAreCountedByWhatTheirStateIsWordedFrom(t *testing.T) {
	a, now, start := listFleet(t)
	leases := assignListed(t, a, now, start, []listedJob{
		{0, "small", "acme/api", ciMain},
		{time.Minute, "small", "acme/api", ciMain},
		{2 * time.Minute, "small", "acme/api", ciMain},
		{3 * time.Minute, "large", "acme/api", ciMain},
		{4 * time.Minute, "small", "acme/web", ciMain},
		{5 * time.Minute, "small", "acme/web", ciMain},
		{time.Hour, "small", "acme/api", ciMain},
		{2 * time.Hour, "small", "acme/api", ciMain},
		{10 * time.Minute, "small", "acme/web", ciMain},
		{11 * time.Minute, "small", "acme/web", ciMain},
	})

	// THE COLUMNS THE STATE IS WORDED FROM, written as the ledger holds them: two finished
	// jobs of one group, a failure on the other tier, a lease ended with no result, one
	// running, and the rest waiting.
	set := func(stmt, lease string) {
		t.Helper()
		if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), stmt, lease)

			return err
		}); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for _, l := range leases[:2] {
		set(`UPDATE job_history SET result = 'succeeded', started_at = '2026-11-29T09:10:00.000000000Z' WHERE lease_id = $1`, l.ID)
	}
	set(`UPDATE job_history SET result = 'failed', started_at = '2026-11-29T09:10:00.000000000Z' WHERE lease_id = $1`, leases[3].ID)
	set(`UPDATE job_history SET conclusion = 'disrupted' WHERE lease_id = $1`, leases[2].ID)
	set(`UPDATE job_history SET started_at = '2026-11-29T09:10:00.000000000Z' WHERE lease_id = $1`, leases[4].ID)
	// A REPOSITORY NOT RECORDED is counted as none, and an end recorded as empty is no end.
	set(`UPDATE job_history SET repo = NULL WHERE lease_id = $1`, leases[8].ID)
	set(`UPDATE job_history SET conclusion = '' WHERE lease_id = $1`, leases[9].ID)

	counts, partial, err := a.CountJobStates(t.Context(), start, start.Add(time.Hour))
	if err != nil || partial {
		t.Fatalf("CountJobStates: %v, partial %v", err, partial)
	}

	// The job assigned at the window's end and the one after it are not counted.
	want := []JobStateCount{
		{Repo: "", Tier: "small", Result: "", Jobs: 1},
		{Repo: "acme/api", Tier: "large", Result: "failed", Started: true, Jobs: 1},
		{Repo: "acme/api", Tier: "small", Result: "", Concluded: true, Jobs: 1},
		{Repo: "acme/api", Tier: "small", Result: "succeeded", Started: true, Jobs: 2},
		{Repo: "acme/web", Tier: "small", Result: "", Jobs: 2},
		{Repo: "acme/web", Tier: "small", Result: "", Started: true, Jobs: 1},
	}
	unprovedCounts(want)
	if !slices.Equal(counts, want) {
		t.Errorf("counts =\n%+v\nwant\n%+v", counts, want)
	}

	// THE BOUND IS ON JOBS, NEWEST FIRST: a window of exactly the bound is whole; one of a job
	// more is partial, since it held more than the bound, though that one job is counted; and one
	// of more still counts one job past the bound, the window's oldest left out.
	const jobs = 8
	whole, partial, err := a.countJobStates(t.Context(), start, start.Add(time.Hour), jobs)
	if err != nil || partial || sumOf(whole) != jobs {
		t.Errorf("a window of exactly the bound: %d jobs, partial %v, %v; want all %d, whole", sumOf(whole), partial,
			err, jobs)
	}
	justOver, partial, err := a.countJobStates(t.Context(), start, start.Add(time.Hour), jobs-1)
	if err != nil || !partial || sumOf(justOver) != jobs {
		t.Errorf("a window of one job over the bound: %d jobs, partial %v, %v; want all %d, partial",
			sumOf(justOver), partial, err, jobs)
	}
	cut, partial, err := a.countJobStates(t.Context(), start, start.Add(time.Hour), jobs-2)
	// The window's oldest job, the first of the two that succeeded, is the one left out.
	wantCut := []JobStateCount{
		{Repo: "", Tier: "small", Result: "", Jobs: 1},
		{Repo: "acme/api", Tier: "large", Result: "failed", Started: true, Jobs: 1},
		{Repo: "acme/api", Tier: "small", Result: "", Concluded: true, Jobs: 1},
		{Repo: "acme/api", Tier: "small", Result: "succeeded", Started: true, Jobs: 1},
		{Repo: "acme/web", Tier: "small", Result: "", Jobs: 2},
		{Repo: "acme/web", Tier: "small", Result: "", Started: true, Jobs: 1},
	}
	unprovedCounts(wantCut)
	if err != nil || !partial || !slices.Equal(cut, wantCut) {
		t.Errorf("a window over the bound: partial %v, %v, counts\n%+v\nwant the newest seven\n%+v", partial, err,
			cut, wantCut)
	}
}

// unprovedCounts gives each count the admission of jobs whose repository's ids were never proved:
// its name alone.
func unprovedCounts(counts []JobStateCount) {
	for i := range counts {
		counts[i].Admission = JobRepository{Name: counts[i].Repo}
	}
}

func sumOf(counts []JobStateCount) int64 {
	var n int64
	for _, c := range counts {
		n += c.Jobs
	}

	return n
}
