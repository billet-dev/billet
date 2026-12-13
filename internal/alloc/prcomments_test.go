package alloc

import (
	"database/sql"
	"testing"
	"time"
)

// A RUN'S PULL REQUESTS ARE RECORDED WITH ITS PROOF (#519): a list read is recorded with its read, a list
// not read records nothing, and a pull request's jobs are those of its runs whose ids are proved its base
// repository's, never a job proved another's or not proved at all.
func TestAPullRequestsJobsAreItsProvedRunsOwn(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	seedRerunRow(t, a, rerunRow{lease: "pr-a", githubRunID: 31})
	seedRerunRow(t, a, rerunRow{lease: "pr-b", githubRunID: 31})
	seedRerunRow(t, a, rerunRow{lease: "unproved", githubRunID: 32})
	seedRerunRow(t, a, rerunRow{lease: "unread", githubRunID: 33})
	seedRerunRow(t, a, rerunRow{lease: "fork", githubRunID: 34})

	since := time.Now().Add(-48 * time.Hour)
	seven := RunPullRequests{Read: true, List: []RunPullRequest{{Number: 7, BaseRepositoryID: 1428}}}

	if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 31, 1428, 3456, seven); err != nil {
		t.Fatal(err)
	}
	// A RUN LISTING PR 7 WHOSE JOBS ARE NOT PROVED: its list is recorded, its job is not 7's.
	if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 32, 1428, 3456, seven); err != nil {
		t.Fatal(err)
	}
	exec(t, a, `UPDATE job_history SET repository_run_id = 0 WHERE lease_id = 'unproved'`)
	// A RUN WHOSE LIST WAS NOT READ: its ids are proved, and it is no pull request's.
	if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 33, 1428, 3456, RunPullRequests{}); err != nil {
		t.Fatal(err)
	}
	// A RUN LISTING ANOTHER REPOSITORY'S PULL REQUEST AS ITS BASE: never listed under either.
	if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 34, 1428, 3456,
		RunPullRequests{Read: true, List: []RunPullRequest{{Number: 7, BaseRepositoryID: 99}}}); err != nil {
		t.Fatal(err)
	}

	prs, err := a.PullRequestsWithJobs(t.Context(), since, 10)
	if err != nil || len(prs) != 1 || prs[0] != (PullRequestRef{RepositoryID: 1428, Number: 7}) {
		t.Fatalf("PullRequestsWithJobs = %+v, %v; want acme/api's 7 alone", prs, err)
	}

	jobs, err := a.PullRequestJobs(t.Context(), prs[0], since)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, j := range jobs {
		got[j.LeaseID] = true
	}
	if len(got) != 2 || !got["pr-a"] || !got["pr-b"] {
		t.Errorf("7's jobs = %v; want pr-a and pr-b, the proved jobs of its run", got)
	}

	if reads := countRows(t, a, `SELECT COUNT(*) FROM run_pull_request_reads`); reads != 3 {
		t.Errorf("%d runs' reads recorded; want the three read, never the run not read", reads)
	}

	// A LIST THAT IS NOT ONE TO RECORD records nothing, and proves the ids all the same.
	seedRerunRow(t, a, rerunRow{lease: "bad-list", githubRunID: 35})
	if n, err := a.RecordRepositoryProof(t.Context(), "acme/api", 35, 1428, 3456,
		RunPullRequests{Read: true, List: []RunPullRequest{{Number: 0, BaseRepositoryID: 1428}}}); err != nil || n != 1 {
		t.Errorf("a bad list's proof = %d, %v; want its job proved", n, err)
	}
	if reads := countRows(t, a, `SELECT COUNT(*) FROM run_pull_request_reads WHERE run_id = 35`); reads != 0 {
		t.Errorf("a bad list recorded a read (%d)", reads)
	}
}

// A PULL REQUEST'S COMMENT IS RECORDED BY ITS ID AND ITS BODY'S DIGEST, and a body refused apart from it.
func TestAPullRequestsCommentIsRecorded(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	pr := PullRequestRef{RepositoryID: 1428, Number: 7}

	if _, found, err := a.ReadPullRequestComment(t.Context(), pr); err != nil || found {
		t.Fatalf("a pull request with no comment: found %v, %v", found, err)
	}
	if err := a.RecordPullRequestCommentRefused(t.Context(), pr, "refused"); err != nil {
		t.Fatal(err)
	}
	if err := a.RecordPullRequestComment(t.Context(), pr, 1001, "first"); err != nil {
		t.Fatal(err)
	}
	if err := a.RecordPullRequestComment(t.Context(), pr, 1001, "second"); err != nil {
		t.Fatal(err)
	}
	c, found, err := a.ReadPullRequestComment(t.Context(), pr)
	if err != nil || !found || c.CommentID != 1001 || c.BodyHash != "second" || c.RefusedHash != "refused" ||
		c.WrittenAt == "" {
		t.Errorf("the comment's record = %+v, %v, %v", c, found, err)
	}
	for name, err := range map[string]error{
		"no comment": a.RecordPullRequestComment(t.Context(), pr, 0, "x"),
		"no digest":  a.RecordPullRequestComment(t.Context(), pr, 1, ""),
		"no number":  a.RecordPullRequestCommentRefused(t.Context(), PullRequestRef{RepositoryID: 1}, "x"),
	} {
		if err == nil {
			t.Errorf("%s was recorded", name)
		}
	}
}

// countRows is query's one count, read in a transaction.
func countRows(t *testing.T, a *Allocator, query string) int {
	t.Helper()

	var n int
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), query).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}

	return n
}
