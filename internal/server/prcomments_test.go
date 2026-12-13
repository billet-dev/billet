package server

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/prcomment"
)

// fakeCommenter is a target's comments App: it keeps what it was asked, and answers err or the next id.
type fakeCommenter struct {
	mu    sync.Mutex
	asked []PullRequestCommentAsk
	err   error
}

func (f *fakeCommenter) WriteComment(_ context.Context, ask PullRequestCommentAsk) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.asked = append(f.asked, ask)
	if f.err != nil {
		return 0, f.err
	}

	return 1000 + int64(len(f.asked)), nil
}

func (f *fakeCommenter) writes() []PullRequestCommentAsk {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]PullRequestCommentAsk(nil), f.asked...)
}

// commentStack is run 600's two jobs, proved acme/api's (1428), the run listing pull request 7 of the same
// repository, and a control plane commenting through writer for target "acme".
func commentStack(t *testing.T, writer PullRequestCommenter) (*Server, *alloc.Allocator, map[string]Target) {
	t.Helper()

	p, _, _ := startedInRun600(t)
	reader := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api",
		pulls: alloc.RunPullRequests{Read: true, List: []alloc.RunPullRequest{{Number: 7, BaseRepositoryID: 1428}}}}
	targets := map[string]Target{p.l.tier: {Config: config.GitHubTarget{Name: "acme"}, Provisioner: reader}}
	s := New(p.a, reader, []config.Tier{tier(p.l.tier)}, "test", nil, WithPullRequestComments(&PullRequestComments{
		ByTarget: map[string]PullRequestCommenter{"acme": writer}, Edge: "https://billet.example.com"}))
	s.proveRepositoriesOnce(t.Context(), targets, newRepositoryProofSweep(), time.Now())

	return s, p.a, targets
}

// A PULL REQUEST'S COMMENT IS WRITTEN ONCE, AND AGAIN ONLY WHEN ITS BODY CHANGED (#519): by its repository's id
// and number, its body billet's rendering of its own jobs, recorded with the comment's id, which the next write
// edits.
func TestAPullRequestsCommentIsWrittenWhenItChanged(t *testing.T) {
	t.Parallel()

	writer := &fakeCommenter{}
	s, a, targets := commentStack(t, writer)
	pr := alloc.PullRequestRef{RepositoryID: 1428, Number: 7}

	s.writeCommentsOnce(t.Context(), targets, commentHolds{}, time.Now())
	got := writer.writes()
	if len(got) != 1 || got[0].RepositoryID != 1428 || got[0].Number != 7 || got[0].CommentID != 0 ||
		got[0].Marker != prcomment.Marker || !strings.HasPrefix(got[0].Body, prcomment.Marker) ||
		!strings.Contains(got[0].Body, "ran 2 jobs of this pull request") {
		t.Fatalf("the first pass wrote %+v; want pull request 7's comment of its two jobs", got)
	}
	rec, found, err := a.ReadPullRequestComment(t.Context(), pr)
	if err != nil || !found || rec.CommentID != 1001 || rec.BodyHash != prcomment.Hash(got[0].Body) {
		t.Fatalf("the comment's record = %+v, %v, %v", rec, found, err)
	}

	// NOTHING CHANGED, NOTHING WRITTEN.
	s.writeCommentsOnce(t.Context(), targets, commentHolds{}, time.Now())
	if n := len(writer.writes()); n != 1 {
		t.Errorf("a pass with nothing changed wrote %d times", n-1)
	}

	// A JOB'S RESULT CHANGES THE BODY, which edits the comment recorded.
	for _, j := range jobsOf(t, a, pr) {
		if err := a.RecordJobResult(t.Context(), j.LeaseID, alloc.ResultSucceeded, j.GitHubRunID); err != nil {
			t.Fatal(err)
		}
	}
	s.writeCommentsOnce(t.Context(), targets, commentHolds{}, time.Now())
	got = writer.writes()
	if len(got) != 2 || got[1].CommentID != 1001 || !strings.Contains(got[1].Body, "2 succeeded") {
		t.Errorf("a pass after the results wrote %+v; want comment 1001 edited to say both succeeded", got[1:])
	}
}

func jobsOf(t *testing.T, a *alloc.Allocator, pr alloc.PullRequestRef) []alloc.JobSummary {
	t.Helper()

	jobs, err := a.PullRequestJobs(t.Context(), pr, time.Now().Add(-time.Hour))
	if err != nil || len(jobs) == 0 {
		t.Fatalf("pull request %+v's jobs: %v, %v", pr, jobs, err)
	}

	return jobs
}

// A BODY GITHUB REFUSED IS NOT SENT AGAIN, and a pull request the App does not reach, or whose write failed, is
// left alone for a while, never asked again on every pass.
func TestACommentNotWrittenIsNotAskedOnEveryPass(t *testing.T) {
	t.Parallel()

	refused := &fakeCommenter{err: ErrCommentRefused}
	s, a, targets := commentStack(t, refused)
	s.writeCommentsOnce(t.Context(), targets, commentHolds{}, time.Now())
	s.writeCommentsOnce(t.Context(), targets, commentHolds{}, time.Now())
	if n := len(refused.writes()); n != 1 {
		t.Errorf("a refused body was sent %d times", n)
	}
	if rec, _, err := a.ReadPullRequestComment(t.Context(), alloc.PullRequestRef{RepositoryID: 1428, Number: 7}); err != nil ||
		rec.RefusedHash == "" || rec.CommentID != 0 {
		t.Errorf("the refusal's record = %+v, %v", rec, err)
	}

	for name, tc := range map[string]struct {
		err  error
		wait time.Duration
	}{
		"not reached": {ErrCommentNotReached, commentNotReachedFor},
		"failed":      {errors.New("connection reset"), commentRetryFor},
	} {
		writer := &fakeCommenter{err: tc.err}
		s, _, targets := commentStack(t, writer)
		holds, now := commentHolds{}, time.Now()
		s.writeCommentsOnce(t.Context(), targets, holds, now)
		s.writeCommentsOnce(t.Context(), targets, holds, now.Add(tc.wait-time.Second))
		if n := len(writer.writes()); n != 1 {
			t.Errorf("%s: asked %d times within its wait", name, n)
		}
		s.writeCommentsOnce(t.Context(), targets, holds, now.Add(tc.wait))
		if n := len(writer.writes()); n != 2 {
			t.Errorf("%s: asked %d times once its wait passed, want 2", name, n)
		}
	}
}

// A PULL REQUEST WHOSE JOBS RAN FOR A TARGET WITH NO COMMENTS APP IS NOT COMMENTED ON.
func TestNoCommentWithoutTheTargetsCommentsApp(t *testing.T) {
	t.Parallel()

	writer := &fakeCommenter{}
	s, _, targets := commentStack(t, writer)
	s.comments.ByTarget = map[string]PullRequestCommenter{"other": writer}
	s.writeCommentsOnce(t.Context(), targets, commentHolds{}, time.Now())
	if n := len(writer.writes()); n != 0 {
		t.Errorf("a pull request of a target with no comments App was commented on %d times", n)
	}
}

// A COMMENT SHOWS EACH WORKFLOW'S NEWEST RUN ATTEMPT ALONE, by its file's name.
func TestACommentShowsEachWorkflowsNewestAttempt(t *testing.T) {
	t.Parallel()

	jobs := []alloc.JobSummary{
		{LeaseID: "a", WorkflowRef: "acme/api/.github/workflows/ci.yml@refs/pull/7/merge", JobName: "test",
			GitHubRunID: 600, RunAttempt: 1, Result: "failed"},
		{LeaseID: "b", WorkflowRef: "acme/api/.github/workflows/ci.yml@refs/pull/7/merge", JobName: "test",
			GitHubRunID: 600, RunAttempt: 2, StartedAt: "2026-12-13T10:00:00Z"},
		{LeaseID: "c", WorkflowRef: "acme/api/.github/workflows/lint.yml@refs/pull/7/merge", JobName: "lint",
			GitHubRunID: 601, RunAttempt: 1, Result: "succeeded"},
		{LeaseID: "d", WorkflowRef: "acme/api/.github/workflows/lint.yml@refs/pull/7/merge", JobName: "lint",
			GitHubRunID: 599, RunAttempt: 3, Result: "failed"},
	}
	got := commentJobs(jobs)
	if len(got) != 2 || got[0].Lease != "b" || got[0].Workflow != "ci.yml" || got[0].State != prcomment.Running ||
		!got[0].Rerun || got[1].Lease != "c" || got[1].Workflow != "lint.yml" || got[1].State != prcomment.Finished {
		t.Errorf("commentJobs = %+v; want ci.yml's second attempt and lint.yml's newest run", got)
	}
}
