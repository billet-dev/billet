package server

import (
	"context"
	"errors"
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
	// ErrCommentRefused is GitHub refusing a comment's body (too large, a conversation locked):
	// that body is not sent again.
	ErrCommentRefused = errors.New("server: GitHub refused the comment")
	// ErrCommentNotReached is a pull request the comments App does not reach: a repository its
	// installation does not cover (its owner did not opt it in), or no such pull request.
	ErrCommentNotReached = errors.New("server: the comments App does not reach the pull request")
)

// PullRequestCommenter writes billet's one comment on a pull request through a target's
// comments App, and answers the comment's id.
type PullRequestCommenter interface {
	WriteComment(ctx context.Context, ask PullRequestCommentAsk) (int64, error)
}

// PullRequestCommentAsk is the comment to write: its pull request by its repository's id and
// number, its body opening with its marker, and the comment billet recorded writing there, zero
// for none.
type PullRequestCommentAsk struct {
	RepositoryID, Number, CommentID int64
	Body, Marker                    string
}

// PullRequestComments is `server.pull_request_comments` turned on: each target's comments App by
// the target's name, and the edge's origin each job's page is linked on, empty for none.
type PullRequestComments struct {
	ByTarget map[string]PullRequestCommenter
	Edge     string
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
	// commentEvery is how often the loop looks for comments due: once a minute, so a pull
	// request's comment is written at most once a minute.
	commentEvery = time.Minute
	// commentRecent is how far back a pull request's newest job makes its comment due.
	commentRecent = 72 * time.Hour
	// commentWindow is how far back a pull request's jobs are shown: the window its runs' pull
	// requests are recorded in.
	commentWindow = repositoryProofWindow
	// commentsAPass is the most pull requests one pass looks at, the newest first.
	commentsAPass = 50
	// commentNotReachedFor is how long a pull request the App does not reach is left alone, and
	// commentRetryFor one whose write failed otherwise.
	commentNotReachedFor = time.Hour
	commentRetryFor      = 5 * time.Minute
)

// commentHolds is the pull requests a pass leaves alone until a time.
type commentHolds map[alloc.PullRequestRef]time.Time

// writeComments writes the comments due until ctx ends.
func (s *Server) writeComments(ctx context.Context, targets map[string]Target) {
	holds := commentHolds{}
	tick := time.NewTicker(commentEvery)
	defer tick.Stop()

	for {
		s.writeCommentsOnce(ctx, targets, holds, time.Now())

		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// writeCommentsOnce is one pass: each pull request with a job recent enough, not held, whose body
// changed since it was written and is not one GitHub refused, written through its jobs' target's
// comments App.
func (s *Server) writeCommentsOnce(ctx context.Context, targets map[string]Target, holds commentHolds, now time.Time) {
	for pr, until := range holds {
		if !now.Before(until) {
			delete(holds, pr)
		}
	}

	prs, err := s.alloc.PullRequestsWithJobs(ctx, now.Add(-commentRecent), commentsAPass)
	if err != nil {
		s.log.Warn("could not list the pull requests whose comments may be due; trying again", "error", err)

		return
	}

	for _, pr := range prs {
		if ctx.Err() != nil {
			return
		}
		if _, held := holds[pr]; held {
			continue
		}
		if err := s.writeComment(ctx, targets, pr); err != nil {
			wait := commentRetryFor
			if errors.Is(err, ErrCommentNotReached) {
				wait = commentNotReachedFor
			}
			holds[pr] = now.Add(wait)
			s.log.Info("a pull request's comment was not written; trying again later", "repository_id",
				pr.RepositoryID, "number", pr.Number, "after", wait, "error", err)
		}
	}
}

// writeComment writes one pull request's comment if its body changed.
func (s *Server) writeComment(ctx context.Context, targets map[string]Target, pr alloc.PullRequestRef) error {
	jobs, err := s.alloc.PullRequestJobs(ctx, pr, time.Now().Add(-commentWindow))
	if err != nil || len(jobs) == 0 {
		return err
	}

	writer, ok := s.commenterOf(targets, jobs)
	if !ok {
		return nil
	}

	body := prcomment.Render(prcomment.Comment{Jobs: commentJobs(jobs), Edge: s.comments.Edge})
	hash := prcomment.Hash(body)

	rec, found, err := s.alloc.ReadPullRequestComment(ctx, pr)
	if err != nil {
		return err
	}
	if found && (rec.BodyHash == hash || rec.RefusedHash == hash) {
		return nil
	}

	id, err := writer.WriteComment(ctx, PullRequestCommentAsk{RepositoryID: pr.RepositoryID, Number: pr.Number,
		CommentID: rec.CommentID, Body: body, Marker: prcomment.Marker})
	switch {
	case errors.Is(err, ErrCommentRefused):
		return s.alloc.RecordPullRequestCommentRefused(ctx, pr, hash)
	case err != nil:
		return err
	}

	return s.alloc.RecordPullRequestComment(ctx, pr, id, hash)
}

// commenterOf is the comments App of the one target every job ran for; none where the jobs ran
// for more than one target, or for one holding no comments App, since which App speaks for the
// pull request must not depend on the order its jobs were read.
func (s *Server) commenterOf(targets map[string]Target, jobs []alloc.JobSummary) (PullRequestCommenter, bool) {
	name := ""
	for i := range jobs {
		t, ok := targets[jobs[i].Tier]
		if !ok || (name != "" && t.Config.Name != name) {
			return nil, false
		}
		name = t.Config.Name
	}
	w, ok := s.comments.ByTarget[name]

	return w, ok
}

// commentJobs is a pull request's jobs as its comment shows them: of each workflow, the jobs of
// its newest run attempt alone, as the pull request now stands.
func commentJobs(jobs []alloc.JobSummary) []prcomment.Job {
	type attempt struct{ run, attempt int64 }
	newest := map[string]attempt{}
	for i := range jobs {
		w, at := workflowOf(jobs[i].WorkflowRef), attempt{jobs[i].GitHubRunID, jobs[i].RunAttempt}
		if n, ok := newest[w]; !ok || at.run > n.run || at.run == n.run && at.attempt > n.attempt {
			newest[w] = at
		}
	}

	var out []prcomment.Job
	for i := range jobs {
		j := &jobs[i]
		w := workflowOf(j.WorkflowRef)
		if (attempt{j.GitHubRunID, j.RunAttempt}) != newest[w] {
			continue
		}
		job := prcomment.Job{Workflow: w, Name: j.JobName, Tier: j.Tier, Result: j.Result, Lease: j.LeaseID,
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

// workflowOf is a workflow's file, as its ref names it (owner/repository/.github/workflows/ci.yml@ref
// is ci.yml), or the ref whole where it names none.
func workflowOf(ref string) string {
	path, _, _ := strings.Cut(ref, "@")
	if i := strings.LastIndex(path, "/"); i >= 0 && i+1 < len(path) {
		return path[i+1:]
	}

	return path
}
