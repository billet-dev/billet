package alloc

import (
	"database/sql"
	"testing"
	"time"
)

// A RUN'S PROOF BINDS EVERY JOB OF THE RUN UNDER THE NAME IT WAS READ BY, AND NO OTHER (#519): a
// job still waiting is its assigned run's, a row of another repository name is not bound, a row
// whose run is recorded after its proof is unproved and listed again, and zero ids are refused.
func TestARunsProofBindsItsJobsUnderTheNameItWasReadBy(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	seedRerunRow(t, a, rerunRow{lease: "started", githubRunID: 31})
	seedRerunRow(t, a, rerunRow{lease: "waiting", githubRunID: 99})
	seedRerunRow(t, a, rerunRow{lease: "other-name", githubRunID: 31, repo: "acme/web"})
	seedRerunRow(t, a, rerunRow{lease: "moves", githubRunID: 99})
	exec(t, a,
		`UPDATE job_history SET github_run_id = 0, run_id = 31 WHERE lease_id = 'waiting'`,
		`UPDATE job_history SET github_run_id = 0, run_id = 31 WHERE lease_id = 'moves'`)

	awaiting := func() map[string]int64 {
		t.Helper()
		jobs, err := a.JobsAwaitingRepositoryProof(t.Context(), time.Now().Add(-48*time.Hour), time.Now(),
			RepositoryProofCursor{}, 100)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]int64{}
		for _, j := range jobs {
			out[j.LeaseID] = j.RunID
		}

		return out
	}
	if got := awaiting(); got["started"] != 31 || got["waiting"] != 31 || got["other-name"] != 31 || got["moves"] != 31 {
		t.Fatalf("awaiting = %v; want every job, each by the run it names", got)
	}

	n, err := a.RecordRepositoryProof(t.Context(), "acme/api", 31, 1428, 3456)
	if err != nil || n != 3 {
		t.Fatalf("RecordRepositoryProof = %d, %v; want the run's three jobs under that name", n, err)
	}
	proved := func(lease string) bool {
		t.Helper()
		rec, err := a.Job(t.Context(), lease)
		if err != nil {
			t.Fatal(err)
		}
		repo, owner, ok := rec.ProvedRepository()

		return ok && repo == 1428 && owner == 3456
	}
	for lease, want := range map[string]bool{"started": true, "waiting": true, "moves": true, "other-name": false} {
		if got := proved(lease); got != want {
			t.Errorf("%s proved %v; want %v", lease, got, want)
		}
	}
	if got := awaiting(); len(got) != 1 || got["other-name"] != 31 {
		t.Errorf("awaiting after the proof = %v; want only the other name's job", got)
	}

	// A POOLED RUNNER GIVEN ANOTHER RUN'S JOB when it starts names that run now, which no proof read.
	exec(t, a, `UPDATE job_history SET github_run_id = 32 WHERE lease_id = 'moves'`)
	if proved("moves") {
		t.Error("a job whose run was recorded after its proof is still proved")
	}
	if got := awaiting(); got["moves"] != 32 {
		t.Errorf("awaiting = %v; want the moved job listed again by its new run", got)
	}

	for _, ids := range [][2]int64{{0, 3456}, {1428, 0}, {-1, 3456}} {
		if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 32, ids[0], ids[1]); err == nil {
			t.Errorf("ids %v were recorded; want them refused", ids)
		}
	}
}

// THE JOBS AWAITING A PROOF ARE PAGED NEWEST FIRST, the cursor going on below the page before.
func TestTheJobsAwaitingAProofArePaged(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	for _, lease := range []string{"a", "b", "c"} {
		seedRerunRow(t, a, rerunRow{lease: lease, githubRunID: 40})
	}
	exec(t, a,
		`UPDATE job_history SET queued_at = '2026-12-12T10:00:00.000000000Z' WHERE lease_id = 'a'`,
		`UPDATE job_history SET queued_at = '2026-12-12T10:00:01.000000000Z' WHERE lease_id = 'b'`,
		`UPDATE job_history SET queued_at = '2026-12-12T10:00:02.000000000Z' WHERE lease_id = 'c'`)
	since, until := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)

	var seen []string
	cursor := RepositoryProofCursor{}
	for range 4 {
		page, err := a.JobsAwaitingRepositoryProof(t.Context(), since, until, cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range page {
			seen = append(seen, j.LeaseID)
		}
		if len(page) < 2 {
			break
		}
		cursor = page[len(page)-1].Cursor
	}
	if len(seen) != 3 || seen[0] != "c" || seen[1] != "b" || seen[2] != "a" {
		t.Errorf("paged %v; want c, b, a, each once", seen)
	}
}

// exec runs statements on the allocator's ledger.
func exec(t *testing.T, a *Allocator, stmts ...string) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, stmt := range stmts {
			if _, err := tx.ExecContext(t.Context(), stmt); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
