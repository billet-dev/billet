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

// PULL REQUESTS ARE DUE IN TURN, by their next time, one never looked at first; a stale comment is due though no
// job is left to make it so.
func TestPullRequestsAreDueInTurn(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	seedRerunRow(t, a, rerunRow{lease: "job", githubRunID: 31})
	seedRerunRow(t, a, rerunRow{lease: "other", githubRunID: 32})
	for run, n := range map[int64]int64{31: 7, 32: 8} {
		if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", run, 1428, 3456,
			RunPullRequests{Read: true, List: []RunPullRequest{{Number: n, BaseRepositoryID: 1428}}}); err != nil {
			t.Fatal(err)
		}
	}
	pr7, pr8 := PullRequestRef{RepositoryID: 1428, Number: 7}, PullRequestRef{RepositoryID: 1428, Number: 8}
	since, now := time.Now().Add(-48*time.Hour), time.Now()
	due := func(at time.Time) []int64 {
		t.Helper()
		prs, err := a.PullRequestsDue(t.Context(), since, at, 10)
		if err != nil {
			t.Fatal(err)
		}
		var out []int64
		for _, pr := range prs {
			out = append(out, pr.Number)
		}

		return out
	}

	if got := due(now); len(got) != 2 {
		t.Fatalf("pull requests never looked at = %v; want both", got)
	}
	if err := a.RecordPullRequestCommentNext(t.Context(), pr7, now.Add(time.Minute), true, 0); err != nil {
		t.Fatal(err)
	}
	if got := due(now.Add(30 * time.Second)); len(got) != 1 || got[0] != 8 {
		t.Errorf("before 7's next time = %v; want 8 alone", got)
	}
	if err := a.RecordPullRequestCommentNext(t.Context(), pr8, now.Add(2*time.Minute), true, 0); err != nil {
		t.Fatal(err)
	}
	if got := due(now.Add(3 * time.Minute)); len(got) != 2 || got[0] != 7 || got[1] != 8 {
		t.Errorf("past both next times = %v; want 7 then 8, the earlier next time first", got)
	}

	// A RUN READ AGAIN LISTING NONE leaves 7 with no job, and its comment stale: due by that alone.
	if err := a.RecordPullRequestComment(t.Context(), pr7, 1001, "x", writerAcme, now.Add(time.Minute), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 31, 1428, 3456, RunPullRequests{Read: true}); err != nil {
		t.Fatal(err)
	}
	c, _, err := a.ReadPullRequestComment(t.Context(), pr7)
	if err != nil || !c.Stale() {
		t.Fatalf("7's comment after its run left it: %+v, %v; want stale", c, err)
	}
	if got := due(now.Add(3 * time.Minute)); len(got) != 2 || got[0] != 7 {
		t.Errorf("a stale comment with no job = %v; want 7 due", got)
	}

	// A LOOK THAT READ AN OLDER REVISION settles nothing past it: a read that raced it keeps the comment stale.
	if err := a.RecordPullRequestCommentNext(t.Context(), pr7, now.Add(4*time.Minute), true, c.StaleRevision-1); err != nil {
		t.Fatal(err)
	}
	if again, _, err := a.ReadPullRequestComment(t.Context(), pr7); err != nil || !again.Stale() {
		t.Errorf("a look settling an older revision left %+v, %v; want still stale", again, err)
	}
	if err := a.RecordPullRequestCommentNext(t.Context(), pr7, now.Add(4*time.Minute), true, c.StaleRevision); err != nil {
		t.Fatal(err)
	}
	if got := due(now.Add(5 * time.Minute)); len(got) != 1 || got[0] != 8 {
		t.Errorf("a settled comment with no job = %v; want 8 alone", got)
	}
}

// A PULL REQUEST'S COMMENT IS RECORDED BY ITS ID, ITS BODY'S DIGEST AND ITS TARGET, a create asked apart, and
// every refused body kept, a refusal ending the create's wait.
func TestAPullRequestsCommentIsRecorded(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	pr := PullRequestRef{RepositoryID: 1428, Number: 7}
	now := time.Now()

	if _, found, err := a.ReadPullRequestComment(t.Context(), pr); err != nil || found {
		t.Fatalf("a pull request with no comment: found %v, %v", found, err)
	}
	if err := a.RecordPullRequestCommentCreateAsked(t.Context(), pr, now, writerAcme); err != nil {
		t.Fatal(err)
	}
	if c, _, err := a.ReadPullRequestComment(t.Context(), pr); err != nil || c.CreateAskedAt != ts(now) || c.CommentID != 0 {
		t.Errorf("a create asked: %+v, %v", c, err)
	}
	for _, hash := range []string{"a", "b"} {
		if err := a.RecordPullRequestBodyRefused(t.Context(), pr, hash, now.Add(time.Minute), 0); err != nil {
			t.Fatal(err)
		}
	}
	if c, _, err := a.ReadPullRequestComment(t.Context(), pr); err != nil || c.CreateAskedAt != "" {
		t.Errorf("a refusal left the create asked: %+v, %v", c, err)
	}
	for hash, want := range map[string]bool{"a": true, "b": true, "c": false} {
		if got, err := a.PullRequestBodyRefused(t.Context(), pr, hash); err != nil || got != want {
			t.Errorf("body %s refused %v, %v; want %v", hash, got, err, want)
		}
	}
	if err := a.RecordPullRequestComment(t.Context(), pr, 1001, "c", writerAcme, now.Add(time.Minute), 0); err != nil {
		t.Fatal(err)
	}
	c, found, err := a.ReadPullRequestComment(t.Context(), pr)
	if err != nil || !found || c.CommentID != 1001 || c.BodyHash != "c" || c.Writer != writerAcme || c.WrittenAt == "" ||
		c.CreateAskedAt != "" || c.Stale() || c.NextAt != ts(now.Add(time.Minute)) {
		t.Errorf("the comment's record = %+v, %v, %v", c, found, err)
	}
	for name, err := range map[string]error{
		"no comment": a.RecordPullRequestComment(t.Context(), pr, 0, "x", writerAcme, now, 0),
		"no digest":  a.RecordPullRequestComment(t.Context(), pr, 1, "", writerAcme, now, 0),
		"no writer":  a.RecordPullRequestComment(t.Context(), pr, 1, "x", CommentWriter{Path: "acme"}, now, 0),
		"no number":  a.RecordPullRequestBodyRefused(t.Context(), PullRequestRef{RepositoryID: 1}, "x", now, 0),
	} {
		if err == nil {
			t.Errorf("%s was recorded", name)
		}
	}
}

// writerAcme is target acme's comments App.
var writerAcme = CommentWriter{Path: "acme", AppID: 7}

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

// ANOTHER REPOSITORY'S RUN LEAVES A PULL REQUEST'S COMMENT ALONE: only a run of the pull request's own repository
// makes its comment stale when it is read again.
func TestAnotherRepositorysRunLeavesACommentAlone(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	seedRerunRow(t, a, rerunRow{lease: "fork", githubRunID: 40, repo: "acme/web"})
	pr := PullRequestRef{RepositoryID: 1428, Number: 7}
	if _, err := a.RecordRepositoryProof(t.Context(), "acme/web", 40, 99, 3456,
		RunPullRequests{Read: true, List: []RunPullRequest{{Number: 7, BaseRepositoryID: 1428}}}); err != nil {
		t.Fatal(err)
	}
	if err := a.RecordPullRequestComment(t.Context(), pr, 1001, "x", writerAcme, time.Now(), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RecordRepositoryProof(t.Context(), "acme/web", 40, 99, 3456, RunPullRequests{Read: true}); err != nil {
		t.Fatal(err)
	}
	if c, _, err := a.ReadPullRequestComment(t.Context(), pr); err != nil || c.Stale() {
		t.Errorf("another repository's run made 7's comment %+v (%v); want it left alone", c, err)
	}
}

// A CREATE ASKED AND NOT ANSWERED IS DUE BY ITSELF, with no job and nothing stale.
func TestAnUnansweredCreateIsDue(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	pr := PullRequestRef{RepositoryID: 1428, Number: 7}
	now := time.Now()
	if err := a.RecordPullRequestCommentCreateAsked(t.Context(), pr, now, writerAcme); err != nil {
		t.Fatal(err)
	}
	prs, err := a.PullRequestsDue(t.Context(), now.Add(-time.Hour), now.Add(time.Minute), 10)
	if err != nil || len(prs) != 1 || prs[0] != pr {
		t.Errorf("due = %+v, %v; want the pull request with a create unanswered", prs, err)
	}
	if err := a.RecordPullRequestComment(t.Context(), pr, 1001, "x", writerAcme, now, 0); err != nil {
		t.Fatal(err)
	}
	if prs, err := a.PullRequestsDue(t.Context(), now.Add(-time.Hour), now.Add(time.Minute), 10); err != nil || len(prs) != 0 {
		t.Errorf("due once answered = %+v, %v; want none", prs, err)
	}
}

// A PULL REQUEST'S ROW MADE BEFORE ITS FIRST COMMENT is marked by a run's read like any other, so a read racing the
// first look is never lost.
func TestARowMadeBeforeTheFirstCommentIsMarked(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	seedRerunRow(t, a, rerunRow{lease: "job", githubRunID: 31})
	pr := PullRequestRef{RepositoryID: 1428, Number: 7}
	if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 31, 1428, 3456,
		RunPullRequests{Read: true, List: []RunPullRequest{{Number: 7, BaseRepositoryID: 1428}}}); err != nil {
		t.Fatal(err)
	}
	if err := a.EnsurePullRequestComment(t.Context(), pr); err != nil {
		t.Fatal(err)
	}
	before, _, err := a.ReadPullRequestComment(t.Context(), pr)
	if err != nil || before.StaleRevision != 0 {
		t.Fatalf("a new row = %+v, %v", before, err)
	}
	if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 31, 1428, 3456, RunPullRequests{Read: true}); err != nil {
		t.Fatal(err)
	}
	if err := a.RecordPullRequestComment(t.Context(), pr, 1001, "x", writerAcme, time.Now(), before.StaleRevision); err != nil {
		t.Fatal(err)
	}
	if after, _, err := a.ReadPullRequestComment(t.Context(), pr); err != nil || !after.Stale() {
		t.Errorf("a first comment written over a read that raced it = %+v, %v; want stale", after, err)
	}
	if err := a.EnsurePullRequestComment(t.Context(), pr); err != nil {
		t.Fatal(err)
	}
	if again, _, err := a.ReadPullRequestComment(t.Context(), pr); err != nil || again.CommentID != 1001 {
		t.Errorf("ensuring a row that stands changed it: %+v, %v", again, err)
	}
}

// A FIRST CREATE REFUSED UNBINDS ITS APP, so a later App may write the pull request's first comment; a comment that
// stands keeps its App.
func TestARefusedFirstCreateUnbindsItsApp(t *testing.T) {
	t.Parallel()

	a := newRerunAllocator(t)
	pr := PullRequestRef{RepositoryID: 1428, Number: 7}
	now := time.Now()
	if err := a.RecordPullRequestCommentCreateAsked(t.Context(), pr, now, writerAcme); err != nil {
		t.Fatal(err)
	}
	if err := a.RecordPullRequestBodyRefused(t.Context(), pr, "x", now, 0); err != nil {
		t.Fatal(err)
	}
	if c, _, err := a.ReadPullRequestComment(t.Context(), pr); err != nil || c.Writer != (CommentWriter{}) {
		t.Errorf("a refused first create left %+v (%v); want no App bound", c, err)
	}

	if err := a.RecordPullRequestComment(t.Context(), pr, 1001, "y", writerAcme, now, 0); err != nil {
		t.Fatal(err)
	}
	if err := a.RecordPullRequestBodyRefused(t.Context(), pr, "z", now, 0); err != nil {
		t.Fatal(err)
	}
	if c, _, err := a.ReadPullRequestComment(t.Context(), pr); err != nil || c.Writer != writerAcme {
		t.Errorf("a refusal over a standing comment left %+v (%v); want its App kept", c, err)
	}
}
