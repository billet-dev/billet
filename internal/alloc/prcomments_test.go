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

	prs, err := a.PullRequestsDue(t.Context(), since, time.Now(), 10)
	if err != nil || len(prs) != 1 || prs[0] != (PullRequestRef{RepositoryID: 1428, Number: 7}) {
		t.Fatalf("PullRequestsDue = %+v, %v; want acme/api's 7 alone", prs, err)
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

// A RUN READ AGAIN REPLACES WHAT IT LISTED: a pull request it no longer lists is no longer its; a list not
// read leaves the last one standing.
func TestARunReadAgainReplacesItsPullRequests(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	seedRerunRow(t, a, rerunRow{lease: "job", githubRunID: 31})
	since := time.Now().Add(-48 * time.Hour)
	listing := func(n int64) RunPullRequests {
		return RunPullRequests{Read: true, List: []RunPullRequest{{Number: n, BaseRepositoryID: 1428}}}
	}
	due := func() []PullRequestRef {
		t.Helper()
		prs, err := a.PullRequestsDue(t.Context(), since, time.Now(), 10)
		if err != nil {
			t.Fatal(err)
		}

		return prs
	}

	for _, pulls := range []RunPullRequests{listing(7), {}} {
		if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 31, 1428, 3456, pulls); err != nil {
			t.Fatal(err)
		}
		if got := due(); len(got) != 1 || got[0].Number != 7 {
			t.Fatalf("after %+v the run's pull requests are %+v; want 7", pulls, got)
		}
	}
	if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 31, 1428, 3456, listing(9)); err != nil {
		t.Fatal(err)
	}
	if got := due(); len(got) != 1 || got[0].Number != 9 {
		t.Errorf("a read listing 9 alone leaves %+v; want 9", got)
	}
	if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 31, 1428, 3456,
		RunPullRequests{Read: true}); err != nil {
		t.Fatal(err)
	}
	if got := due(); len(got) != 0 {
		t.Errorf("a read listing none leaves %+v; want none", got)
	}
}

// A PULL REQUEST IS DUE ONLY WHEN ITS JOBS CHANGED SINCE IT WAS CHECKED, and not before its next time.
func TestAPullRequestIsDueOnlyWhenItsJobsChanged(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	seedRerunRow(t, a, rerunRow{lease: "job", githubRunID: 31})
	if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 31, 1428, 3456,
		RunPullRequests{Read: true, List: []RunPullRequest{{Number: 7, BaseRepositoryID: 1428}}}); err != nil {
		t.Fatal(err)
	}
	pr := PullRequestRef{RepositoryID: 1428, Number: 7}
	since, now := time.Now().Add(-48*time.Hour), time.Now()
	due := func(at time.Time) bool {
		t.Helper()
		prs, err := a.PullRequestsDue(t.Context(), since, at, 10)
		if err != nil {
			t.Fatal(err)
		}

		return len(prs) == 1
	}

	if !due(now) {
		t.Fatal("a pull request never checked is not due")
	}
	if err := a.RecordPullRequestCommentChecked(t.Context(), pr, now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if due(now.Add(2 * time.Minute)) {
		t.Error("a pull request checked since its jobs last changed is due")
	}

	// A JOB'S TIME AFTER THE CHECK, but not before the next time.
	exec(t, a, `UPDATE job_history SET result_at = '`+ts(now.Add(time.Second))+`' WHERE lease_id = 'job'`)
	if due(now.Add(30 * time.Second)) {
		t.Error("a pull request is due before its next time")
	}
	if !due(now.Add(2 * time.Minute)) {
		t.Error("a pull request whose job changed is not due at its next time")
	}

	// A FAILURE MOVES THE NEXT TIME ALONE, keeping the last check.
	if err := a.RecordPullRequestCommentChecked(t.Context(), pr, time.Time{}, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if due(now.Add(30 * time.Minute)) {
		t.Error("a held pull request is due")
	}
	if !due(now.Add(2 * time.Hour)) {
		t.Error("a held pull request whose job changed is not due once its hold passed")
	}
}

// A PULL REQUEST'S COMMENT IS RECORDED BY ITS ID AND ITS BODY'S DIGEST, a create asked apart, and every refused
// body kept.
func TestAPullRequestsCommentIsRecorded(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	pr := PullRequestRef{RepositoryID: 1428, Number: 7}
	now := time.Now()

	if _, found, err := a.ReadPullRequestComment(t.Context(), pr); err != nil || found {
		t.Fatalf("a pull request with no comment: found %v, %v", found, err)
	}
	if err := a.RecordPullRequestCommentCreateAsked(t.Context(), pr); err != nil {
		t.Fatal(err)
	}
	if c, _, err := a.ReadPullRequestComment(t.Context(), pr); err != nil || c.CreateAskedAt == "" || c.CommentID != 0 {
		t.Errorf("a create asked: %+v, %v", c, err)
	}
	for _, hash := range []string{"a", "b"} {
		if err := a.RecordPullRequestBodyRefused(t.Context(), pr, hash, now, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	for hash, want := range map[string]bool{"a": true, "b": true, "c": false} {
		if got, err := a.PullRequestBodyRefused(t.Context(), pr, hash); err != nil || got != want {
			t.Errorf("body %s refused %v, %v; want %v", hash, got, err, want)
		}
	}
	if err := a.RecordPullRequestComment(t.Context(), pr, 1001, "c", now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	c, found, err := a.ReadPullRequestComment(t.Context(), pr)
	if err != nil || !found || c.CommentID != 1001 || c.BodyHash != "c" || c.WrittenAt == "" || c.CreateAskedAt != "" ||
		c.CheckedAt != ts(now) || c.NextAt != ts(now.Add(time.Minute)) {
		t.Errorf("the comment's record = %+v, %v, %v", c, found, err)
	}
	for name, err := range map[string]error{
		"no comment": a.RecordPullRequestComment(t.Context(), pr, 0, "x", now, now),
		"no digest":  a.RecordPullRequestComment(t.Context(), pr, 1, "", now, now),
		"no number":  a.RecordPullRequestBodyRefused(t.Context(), PullRequestRef{RepositoryID: 1}, "x", now, now),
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
