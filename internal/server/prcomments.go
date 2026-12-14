package server

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/prcomment"
)

// A pull request's comment of its own jobs (#519): on the controller alone, beside the
// listeners and unable to stop them, each pull request of its repository's own runs gets one
// comment saying how its jobs ran, edited as they progress, through the comments App of the
// target its jobs ran for. It decides nothing.

var (
	// ErrCommentRefused is GitHub refusing a comment's body itself: that body is not sent again.
	ErrCommentRefused = errors.New("server: GitHub refused the comment's body")
	// ErrCommentNotReached is a pull request the comments App does not reach now: a repository its
	// installation does not cover (its owner did not opt it in), a conversation locked, or no such
	// pull request.
	ErrCommentNotReached = errors.New("server: the comments App does not reach the pull request")
)

// PullRequestCommenter is a target's comments App: a session for one repository's comments, by
// its id, and Settle, which asks again every revocation of a session's token GitHub did not confirm.
type PullRequestCommenter interface {
	Open(ctx context.Context, repositoryID int64) (PullRequestCommentSession, error)
	Settle(ctx context.Context)
}

// PullRequestCommentSession is one repository's comments, written with one token for it, revoked by
// Close.
type PullRequestCommentSession interface {
	// Find is the one comment on the pull request the App wrote that opens with marker, and whether
	// there is one; anything it cannot tell is an error, never "none".
	Find(ctx context.Context, number int64, marker string) (FoundComment, bool, error)
	// Edit replaces the body of the comment id, which GitHub's answer must name.
	Edit(ctx context.Context, id int64, body string) error
	// Create writes a new comment on the pull request and answers its id.
	Create(ctx context.Context, number int64, body string) (int64, error)
	Close(ctx context.Context)
}

// FoundComment is billet's comment on a pull request as GitHub holds it.
type FoundComment struct {
	ID   int64
	Body string
}

// PullRequestComments is `server.pull_request_comments` turned on: each target's comments App by
// the target's name, and the edge's origin each job's page is linked on, empty for none.
type PullRequestComments struct {
	ByTarget map[string]CommentsTarget
	Edge     string
}

// CommentsTarget is a target's comments App and who it is: the target's GitHub path and the App's id,
// which a comment records it was written by.
type CommentsTarget struct {
	Commenter PullRequestCommenter
	Writer    alloc.CommentWriter
}

// sameWriter reports whether a and b are one App: one id, one path without case.
func sameWriter(a, b alloc.CommentWriter) bool {
	return a.AppID == b.AppID && strings.EqualFold(a.Path, b.Path)
}

// writerOf is the target whose comments App is w, and whether one is.
func (c *PullRequestComments) writerOf(w alloc.CommentWriter) (CommentsTarget, bool) {
	for _, t := range c.ByTarget {
		if sameWriter(t.Writer, w) {
			return t, true
		}
	}

	return CommentsTarget{}, false
}

// WithPullRequestComments starts the comments' loop for the targets that hold a comments App.
func WithPullRequestComments(c *PullRequestComments) ControlPlaneOption {
	return func(s *Server) {
		if c != nil && len(c.ByTarget) > 0 {
			s.comments = c
		}
	}
}

const (
	// commentEvery is how often the loop looks for comments due, and how soon after a write a pull
	// request is looked at again: its comment is written at most once a minute, a restart and a
	// slow pass included, by its next time in the ledger.
	commentEvery = time.Minute
	// commentRecent is how far back a pull request's newest job makes its comment due.
	commentRecent = 72 * time.Hour
	// commentWindow is how far back a pull request's jobs are shown: the window its runs' pull
	// requests are recorded in.
	commentWindow = repositoryProofWindow
	// commentsAPass is the most pull requests one pass looks at, in the order of their next time: a
	// pull request looked at is not looked at again for a minute, so the next passes reach the rest
	// and every one is rendered again in turn, whatever of it changed.
	commentsAPass = 100
	// commentNotReachedFor is how long a pull request the App does not reach is left alone, and
	// commentRetryFor one whose write failed otherwise.
	commentNotReachedFor = time.Hour
	commentRetryFor      = 5 * time.Minute
	// commentCreateHold is how long a create asked and not found is waited on before it is asked
	// again: longer than any request of it can take, so one sent by a controller that has since
	// lost its claim is answered, or never will be, before a second is sent.
	commentCreateHold = 5 * time.Minute
	// commentCreateSend is how long after a create is recorded it may still be sent: well inside
	// commentCreateHold, so a controller paused between the record and the send never sends one a
	// successor has already waited out.
	commentCreateSend = 2 * time.Minute
)

// writeComments writes the comments due until ctx ends.
func (s *Server) writeComments(ctx context.Context, targets map[string]Target) {
	tick := time.NewTicker(commentEvery)
	defer tick.Stop()

	for {
		s.writeCommentsOnce(ctx, targets, time.Now())

		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// writeCommentsOnce is one pass: each pull request due, written through its target's comments App
// where its body changed. A pull request's next time is counted from when it was looked at, not
// from the pass's start, so a slow pass never shortens it.
func (s *Server) writeCommentsOnce(ctx context.Context, targets map[string]Target, now time.Time) {
	for _, t := range s.comments.ByTarget {
		t.Commenter.Settle(ctx)
	}

	prs, err := s.alloc.PullRequestsDue(ctx, now.Add(-commentRecent), now, commentsAPass)
	if err != nil {
		s.log.Warn("could not list the pull requests whose comments are due; trying again", "error", err)

		return
	}

	for _, pr := range prs {
		if ctx.Err() != nil {
			return
		}
		err := s.writeComment(ctx, targets, pr, now)
		if err == nil {
			continue
		}
		wait := commentRetryFor
		if errors.Is(err, ErrCommentNotReached) {
			wait = commentNotReachedFor
		}
		s.log.Info("a pull request's comment was not written; trying again later", "repository_id",
			pr.RepositoryID, "number", pr.Number, "after", wait, "error", err)
		if err := s.alloc.RecordPullRequestCommentNext(ctx, pr, fromNow(wait), false, 0); err != nil {
			s.log.Warn("could not record when to look at a pull request's comment again", "error", err)
		}
	}
}

// fromNow is d past the clock as it reads now: a pull request's next time is counted from when it was
// looked at, never from its pass's start.
func fromNow(d time.Duration) time.Time { return time.Now().Add(d) }

// writeComment renders one pull request's comment from its jobs, and writes it where its body
// changed: billet's own comment found first and edited, or one created only where none is found and
// no create asked recently is unanswered. A comment, or a create asked, whose pull request has no job
// left is looked at through the App that wrote it or was asked to: the comment written again with no
// job, the create retired once its wait is out and no comment of billet's is found. It settles the
// comment only up to the stale revision it read before the jobs, so a run's read racing it keeps the
// comment stale.
func (s *Server) writeComment(ctx context.Context, targets map[string]Target, pr alloc.PullRequestRef,
	now time.Time,
) error {
	// THE ROW FIRST, its revision read before the jobs: a run's read racing this look raises it after.
	// Made only where there is none, so a look at a pull request that has one writes nothing for it.
	rec, found, err := s.alloc.ReadPullRequestComment(ctx, pr)
	if err != nil {
		return err
	}
	if !found {
		if err := s.alloc.EnsurePullRequestComment(ctx, pr); err != nil {
			return err
		}
		if rec, _, err = s.alloc.ReadPullRequestComment(ctx, pr); err != nil {
			return err
		}
	}
	seen := rec.StaleRevision
	settled := func() error {
		return s.alloc.RecordPullRequestCommentNext(ctx, pr, fromNow(commentEvery), true, seen)
	}

	jobs, err := s.alloc.PullRequestJobs(ctx, pr, now.Add(-commentWindow))
	if err != nil {
		return err
	}

	var (
		target CommentsTarget
		ok     bool
	)
	switch {
	case len(jobs) > 0:
		target, ok = s.commenterOf(targets, jobs)
		// THE APP THAT WROTE IT, OR WAS ASKED TO, IS THE ONE THAT WRITES IT: another would find none of its
		// own and create a second.
		if ok && rec.Writer != (alloc.CommentWriter{}) && !sameWriter(rec.Writer, target.Writer) {
			ok = false
		}
	case rec.CommentID > 0 || rec.CreateAskedAt != "":
		target, ok = s.comments.writerOf(rec.Writer)
	default:
		return settled()
	}
	if !ok {
		return fmt.Errorf("%w: no one comments App speaks for its jobs and its comment", ErrCommentNotReached)
	}

	body := prcomment.Render(prcomment.Comment{Jobs: commentJobs(jobs), Edge: s.comments.Edge})
	hash := prcomment.Hash(body)

	// A CREATE ASKED AND UNANSWERED IS RESOLVED FIRST, whatever the body now: whether GitHub made it is
	// what the next write depends on.
	refused, err := s.alloc.PullRequestBodyRefused(ctx, pr, hash)
	if err != nil {
		return err
	}
	if rec.CreateAskedAt == "" && (refused || rec.CommentID > 0 && rec.BodyHash == hash) {
		return settled()
	}

	session, err := target.Commenter.Open(ctx, pr.RepositoryID)
	if err != nil {
		return err
	}
	defer session.Close(ctx)

	held, ok, err := session.Find(ctx, pr.Number, prcomment.Marker)
	if err != nil {
		return err
	}

	id := held.ID
	switch {
	case ok && held.Body == body:
		// THE COMMENT ALREADY SAYS IT: a create answered and never recorded, adopted as it stands.
	case ok && refused:
		// THE COMMENT IS FOUND, AND THE BODY IT WOULD SAY IS ONE GITHUB REFUSED: recorded as it stands.
		return s.alloc.RecordPullRequestComment(ctx, pr, held.ID, prcomment.Hash(held.Body), target.Writer,
			fromNow(commentEvery), seen)
	case ok:
		// A COMMENT FOUND THAT THE LEDGER DOES NOT HOLD is recorded with its App before it is edited, so a
		// refusal of the edit keeps it bound to the pull request; its digest is left unknown and its create
		// asked kept, so the pull request stays due and its next look reads GitHub again, whatever this edit's
		// answer was.
		if held.ID != rec.CommentID {
			if err := s.alloc.RecordPullRequestCommentFound(ctx, pr, held.ID, target.Writer); err != nil {
				return err
			}
		}
		err = session.Edit(ctx, held.ID, body)
	default:
		// A CREATE ASKED AND NOT FOUND may still be in flight from a controller that lost its claim.
		if asked, perr := time.Parse(time.RFC3339Nano, rec.CreateAskedAt); perr == nil &&
			now.Before(asked.Add(commentCreateHold)) {
			return s.alloc.RecordPullRequestCommentNext(ctx, pr, asked.Add(commentCreateHold), false, 0)
		}
		// NO JOB, OR A BODY GITHUB REFUSED, AND NO COMMENT FOUND: a create asked and never answered is
		// retired, and nothing is written.
		if len(jobs) == 0 || refused {
			if err := s.alloc.ForgetPullRequestComment(ctx, pr); err != nil {
				return err
			}

			return settled()
		}
		at := time.Now()
		if err := s.alloc.RecordPullRequestCommentCreateAsked(ctx, pr, at, target.Writer); err != nil {
			return err
		}
		// SENT BY ITS RECORD'S DEADLINE OR NOT AT ALL.
		send, cancel := context.WithDeadline(ctx, at.Add(commentCreateSend))
		id, err = session.Create(send, pr.Number, body)
		cancel()
	}

	switch {
	case errors.Is(err, ErrCommentRefused):
		return s.alloc.RecordPullRequestBodyRefused(ctx, pr, hash, fromNow(commentEvery), seen)
	case err != nil:
		return err
	}

	return s.alloc.RecordPullRequestComment(ctx, pr, id, hash, target.Writer, fromNow(commentEvery), seen)
}

// commenterOf is the comments App of the one target every job ran for: each
// job's tier's target, which must be the target its lease recorded (on the lease while it runs, on
// its history once it closed). None where a job's lease recorded none or another, where the jobs
// span targets, or where that target holds no comments App, since which App speaks for the pull
// request must not depend on how a tier is mapped today or the order its jobs were read.
func (s *Server) commenterOf(targets map[string]Target, jobs []alloc.JobSummary) (CommentsTarget, bool) {
	name := ""
	for i := range jobs {
		t, ok := targets[jobs[i].Tier]
		// AN EMPTY RECORD IS NO TARGET'S PATH, so a lease that recorded none refuses too.
		if !ok || (name != "" && t.Config.Name != name) || !strings.EqualFold(jobs[i].GitHubTarget, t.Config.Path()) {
			return CommentsTarget{}, false
		}
		name = t.Config.Name
	}
	w, ok := s.comments.ByTarget[name]

	return w, ok
}

// commentJobs is a pull request's jobs as its comment shows them: of each workflow, by its whole
// path, the jobs of its newest run attempt alone, as the pull request now stands.
func commentJobs(jobs []alloc.JobSummary) []prcomment.Job {
	type attempt struct{ run, attempt int64 }
	newest := map[string]attempt{}
	for i := range jobs {
		w, at := workflowPath(jobs[i].WorkflowRef), attempt{jobs[i].GitHubRunID, jobs[i].RunAttempt}
		if n, ok := newest[w]; !ok || at.run > n.run || at.run == n.run && at.attempt > n.attempt {
			newest[w] = at
		}
	}

	var out []prcomment.Job
	for i := range jobs {
		j := &jobs[i]
		w := workflowPath(j.WorkflowRef)
		if (attempt{j.GitHubRunID, j.RunAttempt}) != newest[w] {
			continue
		}
		job := prcomment.Job{Workflow: workflowFile(w), Name: j.JobName, Tier: j.Tier, Result: j.Result, Lease: j.LeaseID,
			State: prcomment.StateOf(j.Result, j.Conclusion != "", j.StartedAt != ""), Disrupted: j.Disruption != "",
			Rerun: j.RunAttempt > 1}
		if d, ok := j.Wait(); ok {
			job.Wait = &d
		}
		if d, ok := j.Duration(); ok {
			job.Run = &d
		}
		out = append(out, job)
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Lease < out[b].Lease })

	return out
}

// workflowPath is a workflow's ref without its ref: owner/repository/.github/workflows/ci.yml, which
// tells two repositories' ci.yml apart.
func workflowPath(ref string) string {
	path, _, _ := strings.Cut(ref, "@")

	return path
}

// workflowFile is a workflow path's file, ci.yml, or the path whole where it names none.
func workflowFile(path string) string {
	if i := strings.LastIndex(path, "/"); i >= 0 && i+1 < len(path) {
		return path[i+1:]
	}

	return path
}
