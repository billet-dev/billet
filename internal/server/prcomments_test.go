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

// fakeCommenter is a target's comments App over one pull request's comments: it keeps billet's comment as GitHub
// would, what it was asked, and answers err where a test sets one.
type fakeCommenter struct {
	mu       sync.Mutex
	comment  *FoundComment
	next     int64
	creates  []string
	edits    []int64
	opened   int
	closed   int
	settled  int
	findErr  error
	writeErr error
	// createdAndLost answers a create with an error after GitHub holds the comment.
	createdAndLost bool
}

func (f *fakeCommenter) Open(context.Context, int64) (PullRequestCommentSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opened++

	return f, nil
}

func (f *fakeCommenter) Settle(context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settled++
}

func (f *fakeCommenter) Find(context.Context, int64, string) (FoundComment, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.findErr != nil {
		return FoundComment{}, false, f.findErr
	}
	if f.comment == nil {
		return FoundComment{}, false, nil
	}

	return *f.comment, true, nil
}

func (f *fakeCommenter) Edit(_ context.Context, id int64, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.edits = append(f.edits, id)
	if f.writeErr != nil {
		return f.writeErr
	}
	f.comment.Body = body

	return nil
}

func (f *fakeCommenter) Create(_ context.Context, _ int64, body string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates = append(f.creates, body)
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	f.next++
	f.comment = &FoundComment{ID: 1000 + f.next, Body: body}
	if f.createdAndLost {
		return 0, errors.New("connection reset after the create")
	}

	return f.comment.ID, nil
}

func (f *fakeCommenter) Close(context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
}

func (f *fakeCommenter) counts() (creates, edits, opened, closed int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.creates), len(f.edits), f.opened, f.closed
}

var (
	pr7 = alloc.PullRequestRef{RepositoryID: 1428, Number: 7}
	// acmeWriter is the comments App of target acme (org acme), betaWriter another target's.
	acmeWriter = alloc.CommentWriter{Path: "acme", AppID: 7}
	betaWriter = alloc.CommentWriter{Path: "beta", AppID: 8}
)

// commentStack is run 600's two jobs, proved acme/api's (1428), the run listing pull request 7 of the same
// repository, and a control plane commenting through writer for target "acme" (org acme).
func commentStack(t *testing.T, writer PullRequestCommenter) (*Server, *alloc.Allocator, map[string]Target) {
	t.Helper()

	p, runnerA, runnerB := startedInRun600(t)
	// EACH LEASE RECORDS THE TARGET ITS RUNNER WAS REGISTERED ON, as a registration does before it is minted.
	for _, lease := range []string{runnerA.LeaseID, runnerB.LeaseID} {
		l, err := p.a.Lease(t.Context(), lease)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.a.RecordLeaseGitHubTarget(t.Context(), lease, l.Epoch, "acme"); err != nil {
			t.Fatal(err)
		}
	}
	reader := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api",
		pulls: alloc.RunPullRequests{Read: true, List: []alloc.RunPullRequest{{Number: 7, BaseRepositoryID: 1428}}}}
	targets := map[string]Target{p.l.tier: {Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: reader}}
	s := New(p.a, reader, []config.Tier{tier(p.l.tier)}, "test", nil, WithPullRequestComments(&PullRequestComments{
		ByTarget: map[string]CommentsTarget{"acme": {Commenter: writer, Writer: acmeWriter}},
		Edge:     "https://billet.example.com"}))
	s.proveRepositoriesOnce(t.Context(), targets, newRepositoryProofSweep(), time.Now())

	return s, p.a, targets
}

func succeedAll(t *testing.T, a *alloc.Allocator) {
	t.Helper()

	jobs, err := a.PullRequestJobs(t.Context(), pr7, time.Now().Add(-time.Hour))
	if err != nil || len(jobs) == 0 {
		t.Fatalf("pull request 7's jobs: %v, %v", jobs, err)
	}
	for i := range jobs {
		if err := a.RecordJobResult(t.Context(), jobs[i].LeaseID, alloc.ResultSucceeded, jobs[i].GitHubRunID); err != nil {
			t.Fatal(err)
		}
	}
}

// A PULL REQUEST'S COMMENT IS CREATED ONCE, EDITED WHEN ITS BODY CHANGED, AND AT MOST ONCE A MINUTE (#519):
// billet's own found first, its session closed every time, a restart's first pass bound by the same minute.
func TestAPullRequestsCommentIsWrittenWhenItChanged(t *testing.T) {
	t.Parallel()

	writer := &fakeCommenter{}
	s, a, targets := commentStack(t, writer)
	now := time.Now()

	s.writeCommentsOnce(t.Context(), targets, now)
	if creates, edits, _, _ := writer.counts(); creates != 1 || edits != 0 ||
		!strings.Contains(writer.creates[0], "ran 2 jobs of this pull request") ||
		!strings.HasPrefix(writer.creates[0], prcomment.Marker) {
		t.Fatalf("the first pass made %d creates and %d edits: %q", creates, edits, writer.creates)
	}
	rec, _, err := a.ReadPullRequestComment(t.Context(), pr7)
	if err != nil || rec.CommentID != 1001 || rec.BodyHash != prcomment.Hash(writer.creates[0]) || rec.CreateAskedAt != "" {
		t.Fatalf("the comment's record = %+v, %v", rec, err)
	}

	// NOTHING CHANGED, NOTHING WRITTEN, and no session opened: not due, and asked of itself, its body the one written.
	s.writeCommentsOnce(t.Context(), targets, now.Add(2*time.Minute))
	if err := s.writeComment(t.Context(), targets, pr7, now); err != nil {
		t.Fatal(err)
	}
	if creates, edits, opened, _ := writer.counts(); creates != 1 || edits != 0 || opened != 1 {
		t.Errorf("a pass with nothing changed made %d creates, %d edits, %d sessions", creates, edits, opened)
	}

	// CHANGED WITHIN THE MINUTE OF THE WRITE: nothing until the minute passed, even on a new control plane.
	succeedAll(t, a)
	again := New(a, nil, nil, "test", nil, WithPullRequestComments(s.comments))
	again.writeCommentsOnce(t.Context(), targets, now.Add(30*time.Second))
	if _, edits, _, _ := writer.counts(); edits != 0 {
		t.Errorf("a pass within the minute of the last write edited %d times", edits)
	}
	again.writeCommentsOnce(t.Context(), targets, now.Add(3*time.Minute))
	if creates, edits, opened, closed := writer.counts(); creates != 1 || edits != 1 || writer.edits[0] != 1001 ||
		!strings.Contains(writer.comment.Body, "2 succeeded") || opened != closed {
		t.Errorf("after the results: %d creates, edits %v, body %q, %d opened, %d closed", creates, writer.edits,
			writer.comment.Body, opened, closed)
	}
}

// A COMMENT GITHUB HOLDS AND THE LEDGER LOST IS ADOPTED, never written again: as it stands where it says the
// body, edited where it does not.
func TestACommentTheLedgerLostIsAdopted(t *testing.T) {
	t.Parallel()

	writer := &fakeCommenter{createdAndLost: true}
	s, a, targets := commentStack(t, writer)
	now := time.Now()

	s.writeCommentsOnce(t.Context(), targets, now)
	if creates, _, _, _ := writer.counts(); creates != 1 {
		t.Fatalf("the first pass made %d creates", creates)
	}
	if rec, _, err := a.ReadPullRequestComment(t.Context(), pr7); err != nil || rec.CommentID != 0 || rec.CreateAskedAt == "" {
		t.Fatalf("a create answered with an error was recorded as %+v (%v); want asked and not recorded", rec, err)
	}

	// THE NEXT PASS, past its retry: GitHub holds the body it would write, which is adopted as it stands.
	writer.createdAndLost = false
	s.writeCommentsOnce(t.Context(), targets, now.Add(commentRetryFor+time.Second))
	creates, edits, _, _ := writer.counts()
	rec, _, err := a.ReadPullRequestComment(t.Context(), pr7)
	if creates != 1 || edits != 0 || err != nil || rec.CommentID != 1001 || rec.CreateAskedAt != "" {
		t.Errorf("recovery made %d creates and %d edits, recording %+v (%v); want 1001 adopted", creates, edits, rec, err)
	}
}

// A CREATE ASKED AND NOT FOUND IS WAITED ON before it is asked again, so a controller that lost its claim with
// one in flight never leaves two comments.
func TestACreateAskedIsWaitedOn(t *testing.T) {
	t.Parallel()

	writer := &fakeCommenter{}
	s, a, targets := commentStack(t, writer)
	now := time.Now()
	if err := a.RecordPullRequestCommentCreateAsked(t.Context(), pr7, now, acmeWriter); err != nil {
		t.Fatal(err)
	}

	s.writeCommentsOnce(t.Context(), targets, now)
	if creates, _, _, _ := writer.counts(); creates != 0 {
		t.Fatalf("a create asked a moment ago was asked again (%d)", creates)
	}
	s.writeCommentsOnce(t.Context(), targets, now.Add(commentCreateHold-time.Minute))
	if creates, _, _, _ := writer.counts(); creates != 0 {
		t.Errorf("a create asked was asked again within its hold (%d)", creates)
	}
	s.writeCommentsOnce(t.Context(), targets, now.Add(commentCreateHold+time.Minute))
	if creates, _, _, _ := writer.counts(); creates != 1 {
		t.Errorf("a create asked and never answered was not asked again past its hold (%d)", creates)
	}
}

// A BODY GITHUB REFUSED IS NOT SENT AGAIN, every refused one kept; a pull request the App does not reach, or whose
// write failed, is left alone for a while by its next time, whatever control plane looks.
func TestACommentNotWrittenIsNotAskedOnEveryPass(t *testing.T) {
	t.Parallel()

	refused := &fakeCommenter{writeErr: ErrCommentRefused}
	s, a, targets := commentStack(t, refused)
	now := time.Now()
	s.writeCommentsOnce(t.Context(), targets, now)
	// ASKED OF THE PULL REQUEST ITSELF, past the due list, which would not list it unchanged.
	if err := s.writeComment(t.Context(), targets, pr7, now.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if creates, _, opened, _ := refused.counts(); creates != 1 || opened != 1 {
		t.Errorf("a refused body was sent %d times through %d sessions", creates, opened)
	}
	if got, err := a.PullRequestBodyRefused(t.Context(), pr7, prcomment.Hash(refused.creates[0])); err != nil || !got {
		t.Errorf("the refusal was not recorded: %v, %v", got, err)
	}

	for name, tc := range map[string]struct {
		err  error
		wait time.Duration
	}{
		"not reached": {ErrCommentNotReached, commentNotReachedFor},
		"failed":      {errors.New("connection reset"), commentRetryFor},
	} {
		writer := &fakeCommenter{findErr: tc.err}
		s, _, targets := commentStack(t, writer)
		now := time.Now()
		s.writeCommentsOnce(t.Context(), targets, now)
		s.writeCommentsOnce(t.Context(), targets, now.Add(tc.wait-time.Second))
		if _, _, opened, _ := writer.counts(); opened != 1 {
			t.Errorf("%s: asked %d times within its wait", name, opened)
		}
		s.writeCommentsOnce(t.Context(), targets, now.Add(tc.wait+time.Second))
		if _, _, opened, _ := writer.counts(); opened != 2 {
			t.Errorf("%s: asked %d times once its wait passed, want 2", name, opened)
		}
	}
}

// A PULL REQUEST WHOSE JOBS ARE NOT ONE TARGET'S BY BOTH ITS TIERS AND ITS LEASES IS NOT COMMENTED ON: a target
// with no comments App, jobs of two targets, or a job whose lease recorded another target than its tier maps to.
func TestNoCommentWithoutOneTargetsCommentsApp(t *testing.T) {
	t.Parallel()

	writer := &fakeCommenter{}
	s, a, targets := commentStack(t, writer)
	jobs, err := a.PullRequestJobs(t.Context(), pr7, time.Now().Add(-time.Hour))
	if err != nil || len(jobs) != 2 {
		t.Fatalf("pull request 7's jobs: %v, %v", jobs, err)
	}

	if got, ok := s.commenterOf(targets, jobs); !ok || got.Writer != acmeWriter {
		t.Fatal("the pull request's own target's App was not chosen")
	}

	other := map[string]Target{}
	for k, v := range targets {
		other[k] = v
	}
	split := append([]alloc.JobSummary(nil), jobs...)
	split[1].Tier = "elsewhere"
	other["elsewhere"] = Target{Config: config.GitHubTarget{Name: "beta", Org: "beta"}}
	// EACH TARGET HOLDS A COMMENTS APP, so only their disagreement refuses.
	s.comments.ByTarget["beta"] = CommentsTarget{Commenter: writer, Writer: betaWriter}
	if _, ok := s.commenterOf(other, split); ok {
		t.Error("jobs of two targets chose an App")
	}

	recorded := append([]alloc.JobSummary(nil), jobs...)
	recorded[0].GitHubTarget = "beta"
	if _, ok := s.commenterOf(targets, recorded); ok {
		t.Error("a job whose lease recorded another target chose its tier's App")
	}
	recorded[0].GitHubTarget = ""
	if _, ok := s.commenterOf(targets, recorded); ok {
		t.Error("a job whose lease recorded no target chose its tier's App")
	}
	recorded[0].GitHubTarget = "ACME"
	if _, ok := s.commenterOf(targets, recorded); !ok {
		t.Error("a job whose lease recorded its target in another case was refused")
	}

	s.comments.ByTarget = map[string]CommentsTarget{"other": {Commenter: writer, Writer: betaWriter}}
	s.writeCommentsOnce(t.Context(), targets, time.Now())
	if _, _, opened, _ := writer.counts(); opened != 0 {
		t.Errorf("a pull request of a target with no comments App was asked of %d times", opened)
	}
}

// A COMMENT SHOWS EACH WORKFLOW'S NEWEST RUN ATTEMPT ALONE, a workflow by its whole path, so two repositories'
// ci.yml are two workflows.
func TestACommentShowsEachWorkflowsNewestAttempt(t *testing.T) {
	t.Parallel()

	ref := func(repo, file string) string { return repo + "/.github/workflows/" + file + "@refs/pull/7/merge" }
	jobs := []alloc.JobSummary{
		{LeaseID: "a", WorkflowRef: ref("acme/api", "ci.yml"), JobName: "test", GitHubRunID: 600, RunAttempt: 1,
			Result: "failed"},
		{LeaseID: "b", WorkflowRef: ref("acme/api", "ci.yml"), JobName: "test", GitHubRunID: 600, RunAttempt: 2,
			StartedAt: "2026-12-13T10:00:00Z"},
		{LeaseID: "c", WorkflowRef: ref("acme/api", "lint.yml"), JobName: "lint", GitHubRunID: 601, RunAttempt: 1,
			Result: "succeeded"},
		{LeaseID: "d", WorkflowRef: ref("acme/api", "lint.yml"), JobName: "lint", GitHubRunID: 599, RunAttempt: 3,
			Result: "failed"},
		{LeaseID: "e", WorkflowRef: ref("acme/shared", "ci.yml"), JobName: "shared", GitHubRunID: 598, RunAttempt: 1,
			Result: "failed"},
	}
	got := commentJobs(jobs)
	leases := []string{}
	for _, j := range got {
		leases = append(leases, j.Lease)
	}
	if strings.Join(leases, ",") != "b,c,e" || got[0].Workflow != "ci.yml" || got[0].State != prcomment.Running ||
		!got[0].Rerun || got[2].Workflow != "ci.yml" {
		t.Errorf("commentJobs = %+v; want ci.yml's second attempt, lint.yml's newest run and the shared ci.yml", got)
	}
}

// A COMMENT WHOSE PULL REQUEST A RUN NO LONGER LISTS IS WRITTEN AGAIN WITH NO JOB, through the App that wrote it,
// rather than left claiming jobs that are another pull request's now.
func TestAStaleCommentIsWrittenAgainWithNoJob(t *testing.T) {
	t.Parallel()

	writer := &fakeCommenter{}
	s, a, targets := commentStack(t, writer)
	now := time.Now()
	s.writeCommentsOnce(t.Context(), targets, now)
	if creates, _, _, _ := writer.counts(); creates != 1 {
		t.Fatalf("the first pass made %d creates", creates)
	}

	// RUN 600 READ AGAIN, listing no pull request.
	if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 600, 1428, 3456,
		alloc.RunPullRequests{Read: true}); err != nil {
		t.Fatal(err)
	}
	s.writeCommentsOnce(t.Context(), targets, now.Add(2*time.Minute))
	creates, edits, _, _ := writer.counts()
	if creates != 1 || edits != 1 || !strings.Contains(writer.comment.Body, "ran 0 jobs of this pull request") {
		t.Fatalf("after its run left it: %d creates, %d edits, body %q; want it edited to no job", creates, edits,
			writer.comment.Body)
	}
	if rec, _, err := a.ReadPullRequestComment(t.Context(), pr7); err != nil || rec.Stale() {
		t.Errorf("the comment's record after it was written again: %+v, %v; want no longer stale", rec, err)
	}

	// SETTLED, IT IS NOT LOOKED AT AGAIN.
	s.writeCommentsOnce(t.Context(), targets, now.Add(5*time.Minute))
	if _, _, opened, _ := writer.counts(); opened != 2 {
		t.Errorf("a settled comment with no job was looked at again (%d sessions)", opened)
	}
}

// A COMMENT ANOTHER TARGET'S APP WROTE IS NEVER WRITTEN BY THIS ONE, which would find none of its own and create a
// second: could-not-tell, left for an hour.
func TestACommentIsWrittenOnlyByTheAppThatWroteIt(t *testing.T) {
	t.Parallel()

	writer := &fakeCommenter{}
	s, a, targets := commentStack(t, writer)
	if err := a.RecordPullRequestComment(t.Context(), pr7, 900, "earlier", betaWriter, time.Now().Add(-time.Minute),
		0); err != nil {
		t.Fatal(err)
	}

	err := s.writeComment(t.Context(), targets, pr7, time.Now())
	if !errors.Is(err, ErrCommentNotReached) {
		t.Errorf("a comment beta's App wrote, for jobs acme's App speaks for: %v; want not reached", err)
	}
	if _, _, opened, _ := writer.counts(); opened != 0 {
		t.Errorf("acme's App was asked of beta's comment (%d sessions)", opened)
	}
}

// A CREATE ASKED WHOSE PULL REQUEST THEN LOST ITS LAST JOB is looked at by itself: a comment GitHub holds is
// written again with no job, and one never made is retired once its wait is out, nothing created.
func TestALostCreateWithNoJobLeftIsResolved(t *testing.T) {
	t.Parallel()

	for name, held := range map[string]bool{"made": true, "never made": false} {
		writer := &fakeCommenter{}
		s, a, targets := commentStack(t, writer)
		now := time.Now()
		if err := a.RecordPullRequestCommentCreateAsked(t.Context(), pr7, now, acmeWriter); err != nil {
			t.Fatal(err)
		}
		if held {
			writer.comment = &FoundComment{ID: 1001, Body: prcomment.Marker + "\nan older body"}
		}
		if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 600, 1428, 3456,
			alloc.RunPullRequests{Read: true}); err != nil {
			t.Fatal(err)
		}

		s.writeCommentsOnce(t.Context(), targets, now.Add(commentCreateHold+time.Minute))
		creates, edits, opened, _ := writer.counts()
		rec, _, err := a.ReadPullRequestComment(t.Context(), pr7)
		switch {
		case err != nil:
			t.Fatal(err)
		case creates != 0 || opened != 1:
			t.Errorf("%s: %d creates through %d sessions; want none created, one look", name, creates, opened)
		case held && (edits != 1 || rec.CommentID != 1001 || !strings.Contains(writer.comment.Body, "ran 0 jobs")):
			t.Errorf("made: %d edits, recorded %+v, body %q; want it written again with no job", edits, rec,
				writer.comment.Body)
		case !held && (rec.CreateAskedAt != "" || rec.CommentID != 0):
			t.Errorf("never made: recorded %+v; want the create retired and no comment", rec)
		}
	}
}

// A COMMENT RECORDED AND GONE FROM GITHUB IS REPLACED, its record taking the new comment's id.
func TestACommentGoneIsReplaced(t *testing.T) {
	t.Parallel()

	writer := &fakeCommenter{}
	s, a, targets := commentStack(t, writer)
	if err := a.RecordPullRequestComment(t.Context(), pr7, 900, "deleted", acmeWriter, time.Now().Add(-time.Minute),
		0); err != nil {
		t.Fatal(err)
	}
	if err := s.writeComment(t.Context(), targets, pr7, time.Now()); err != nil {
		t.Fatal(err)
	}
	rec, _, err := a.ReadPullRequestComment(t.Context(), pr7)
	if creates, _, _, _ := writer.counts(); err != nil || creates != 1 || rec.CommentID != 1001 || rec.CreateAskedAt != "" {
		t.Errorf("a comment gone: %d creates, recorded %+v (%v); want 1001 created and recorded", creates, rec, err)
	}

	// A REPLACEMENT WHOSE ANSWER IS LOST keeps no trace of the comment it replaced: its create stands alone.
	lost := &fakeCommenter{writeErr: errors.New("connection reset")}
	s2, a2, targets2 := commentStack(t, lost)
	if err := a2.RecordPullRequestComment(t.Context(), pr7, 900, "deleted", acmeWriter, time.Now().Add(-time.Minute),
		0); err != nil {
		t.Fatal(err)
	}
	if err := s2.writeComment(t.Context(), targets2, pr7, time.Now()); err == nil {
		t.Fatal("a create answered with an error was taken for a write")
	}
	if rec, _, err := a2.ReadPullRequestComment(t.Context(), pr7); err != nil || rec.CommentID != 0 || rec.BodyHash != "" ||
		rec.CreateAskedAt == "" {
		t.Errorf("a replacement whose answer was lost recorded %+v (%v); want the old comment gone and the create asked", rec, err)
	}
}

// A CREATE ASKED AND UNANSWERED IS RESOLVED BEFORE A REFUSED BODY IS SKIPPED: the comment GitHub made is found
// and recorded, never left unknown because the body due now is one GitHub refused.
func TestAPendingCreateIsResolvedBeforeARefusalIsSkipped(t *testing.T) {
	t.Parallel()

	writer := &fakeCommenter{}
	s, a, targets := commentStack(t, writer)
	jobs, err := a.PullRequestJobs(t.Context(), pr7, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	body := prcomment.Render(prcomment.Comment{Jobs: commentJobs(jobs), Edge: s.comments.Edge})
	now := time.Now()
	if err := a.RecordPullRequestBodyRefused(t.Context(), pr7, prcomment.Hash(body), now, 0); err != nil {
		t.Fatal(err)
	}
	if err := a.RecordPullRequestCommentCreateAsked(t.Context(), pr7, now.Add(-time.Hour), acmeWriter); err != nil {
		t.Fatal(err)
	}
	writer.comment = &FoundComment{ID: 1001, Body: prcomment.Marker + "\nanother body GitHub made"}

	if err := s.writeComment(t.Context(), targets, pr7, now); err != nil {
		t.Fatal(err)
	}
	creates, edits, _, _ := writer.counts()
	rec, _, err := a.ReadPullRequestComment(t.Context(), pr7)
	if err != nil || creates != 0 || edits != 0 || rec.CommentID != 1001 || rec.CreateAskedAt != "" {
		t.Errorf("%d creates, %d edits, recorded %+v (%v); want the comment GitHub made recorded as it stands", creates,
			edits, rec, err)
	}
}

// A LOOK MAKES ITS PULL REQUEST'S ROW BEFORE IT READS THE JOBS, whatever then fails.
func TestALookMakesItsRowFirst(t *testing.T) {
	t.Parallel()

	writer := &fakeCommenter{findErr: errors.New("connection reset")}
	s, a, targets := commentStack(t, writer)
	if err := s.writeComment(t.Context(), targets, pr7, time.Now()); err == nil {
		t.Fatal("a look whose list failed wrote")
	}
	if _, found, err := a.ReadPullRequestComment(t.Context(), pr7); err != nil || !found {
		t.Errorf("a look that failed left no row: found %v, %v", found, err)
	}
}

// A CREATE ASKED WHOSE BODY GITHUB HAS SINCE REFUSED, AND NOT FOUND, is retired: nothing is created.
func TestARefusedBodyRetiresAnUnfoundCreate(t *testing.T) {
	t.Parallel()

	writer := &fakeCommenter{}
	s, a, targets := commentStack(t, writer)
	jobs, err := a.PullRequestJobs(t.Context(), pr7, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	body := prcomment.Render(prcomment.Comment{Jobs: commentJobs(jobs), Edge: s.comments.Edge})
	now := time.Now()
	if err := a.RecordPullRequestBodyRefused(t.Context(), pr7, prcomment.Hash(body), now, 0); err != nil {
		t.Fatal(err)
	}
	if err := a.RecordPullRequestCommentCreateAsked(t.Context(), pr7, now.Add(-time.Hour), acmeWriter); err != nil {
		t.Fatal(err)
	}
	if err := s.writeComment(t.Context(), targets, pr7, now); err != nil {
		t.Fatal(err)
	}
	rec, _, err := a.ReadPullRequestComment(t.Context(), pr7)
	if creates, _, _, _ := writer.counts(); err != nil || creates != 0 || rec.CreateAskedAt != "" {
		t.Errorf("%d creates, recorded %+v (%v); want the create retired and nothing created", creates, rec, err)
	}
}

// A COMMENT FOUND AND EDITED, WHOSE EDIT GITHUB REFUSES, STAYS BILLET'S AND ITS APP'S: a create whose answer was
// lost is recovered and recorded before its edit, so a refusal never leaves it unbound for another App.
func TestARefusedEditKeepsTheCommentFound(t *testing.T) {
	t.Parallel()

	writer := &fakeCommenter{}
	s, a, targets := commentStack(t, writer)
	now := time.Now()
	if err := a.RecordPullRequestCommentCreateAsked(t.Context(), pr7, now.Add(-time.Hour), acmeWriter); err != nil {
		t.Fatal(err)
	}
	writer.comment = &FoundComment{ID: 1001, Body: prcomment.Marker + "\nan older body"}
	writer.writeErr = ErrCommentRefused

	if err := s.writeComment(t.Context(), targets, pr7, now); err != nil {
		t.Fatal(err)
	}
	rec, _, err := a.ReadPullRequestComment(t.Context(), pr7)
	// ITS DIGEST UNKNOWN, so the next look reads GitHub again rather than trust a body it never confirmed.
	if err != nil || rec.CommentID != 1001 || rec.Writer != acmeWriter || rec.CreateAskedAt != "" || rec.BodyHash != "" {
		t.Errorf("after a refused edit the record is %+v (%v); want 1001 bound to acme's App, its digest unknown", rec, err)
	}
}

// A COMMENT CONFIRMED ABSENT IS FORGOTTEN WHOLE: a recorded comment gone from GitHub, whose pull request lost its
// last job, leaves no id, digest, write time or App behind, so when the job comes back the same body is written again.
func TestACommentConfirmedAbsentIsForgotten(t *testing.T) {
	t.Parallel()

	writer := &fakeCommenter{}
	s, a, targets := commentStack(t, writer)
	jobs, err := a.PullRequestJobs(t.Context(), pr7, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	body := prcomment.Render(prcomment.Comment{Jobs: commentJobs(jobs), Edge: s.comments.Edge})
	now := time.Now()
	if err := a.RecordPullRequestComment(t.Context(), pr7, 900, prcomment.Hash(body), acmeWriter, now, 0); err != nil {
		t.Fatal(err)
	}

	// ITS RUN READ AGAIN LISTING NONE, and GitHub holds no comment of billet's.
	if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 600, 1428, 3456, alloc.RunPullRequests{Read: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.writeComment(t.Context(), targets, pr7, now); err != nil {
		t.Fatal(err)
	}
	rec, _, err := a.ReadPullRequestComment(t.Context(), pr7)
	if err != nil || rec.CommentID != 0 || rec.BodyHash != "" || rec.WrittenAt != "" || rec.CreateAskedAt != "" ||
		rec.Writer != (alloc.CommentWriter{}) {
		t.Fatalf("a comment confirmed absent left %+v (%v); want it forgotten whole", rec, err)
	}

	// THE JOB BACK, THE SAME BODY: written again, never skipped as unchanged.
	if _, err := a.RecordRepositoryProof(t.Context(), "acme/api", 600, 1428, 3456, alloc.RunPullRequests{Read: true,
		List: []alloc.RunPullRequest{{Number: 7, BaseRepositoryID: 1428}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.writeComment(t.Context(), targets, pr7, now); err != nil {
		t.Fatal(err)
	}
	if creates, _, _, _ := writer.counts(); creates != 1 || writer.creates[0] != body {
		t.Errorf("the job back: %d creates; want the original body created again", creates)
	}
}

// A COMMENT FOUND AND EDITED IS READ FROM GITHUB AGAIN until a write is confirmed: its digest is never taken for
// what GitHub holds, and its create stays asked.
func TestAnEditNotConfirmedIsReadAgain(t *testing.T) {
	t.Parallel()

	writer := &fakeCommenter{}
	s, a, targets := commentStack(t, writer)
	now := time.Now()
	if err := a.RecordPullRequestCommentCreateAsked(t.Context(), pr7, now.Add(-time.Hour), acmeWriter); err != nil {
		t.Fatal(err)
	}
	writer.comment = &FoundComment{ID: 1001, Body: prcomment.Marker + "\nan older body"}
	writer.writeErr = errors.New("connection reset after the edit")

	if err := s.writeComment(t.Context(), targets, pr7, now); err == nil {
		t.Fatal("an edit answered with an error was taken for a write")
	}
	rec, _, err := a.ReadPullRequestComment(t.Context(), pr7)
	if err != nil || rec.CommentID != 1001 || rec.BodyHash != "" || rec.CreateAskedAt == "" || rec.WrittenAt != "" ||
		rec.Writer != acmeWriter {
		t.Errorf("an edit not confirmed left %+v (%v); want 1001 bound, its digest unknown, its create still asked", rec, err)
	}
}
