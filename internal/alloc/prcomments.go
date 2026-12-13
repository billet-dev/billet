package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// A pull request's comment of its own jobs (#519): which pull requests of their own
// repositories' runs have jobs, which of those jobs are a pull request's own, and billet's
// record of its one comment on each.

// PullRequestRef is a pull request by its base repository's id and GitHub's number for it.
type PullRequestRef struct {
	RepositoryID int64
	Number       int64
}

// PullRequestsWithJobs is the pull requests of their own repositories' runs that a job was
// assigned for at or after since, the newest first, at most limit: those whose comment may be
// due. Which of their jobs are their own is PullRequestJobs'.
func (a *Allocator) PullRequestsWithJobs(ctx context.Context, since time.Time, limit int) ([]PullRequestRef, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("alloc: a list of pull requests needs a positive limit, not %d", limit)
	}

	var out []PullRequestRef

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListPullRequestsWithJobs(ctx, ledgerdb.ListPullRequestsWithJobsParams{
			Since: since.UTC().Format(time.RFC3339Nano), RowLimit: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list pull requests with jobs: %w", err)
		}
		for _, r := range rows {
			out = append(out, PullRequestRef{RepositoryID: r.BaseRepositoryID, Number: r.Number})
		}

		return nil
	})

	return out, err
}

// PullRequestJobs is a pull request's own jobs assigned at or after since: each job of a run
// whose record listed the pull request with this base repository, whose repository's ids are
// PROVED for that run and name the same repository. A job not proved, or proved another
// repository's, is none of the pull request's, whatever name it recorded.
func (a *Allocator) PullRequestJobs(ctx context.Context, pr PullRequestRef, since time.Time) ([]JobSummary, error) {
	if pr.RepositoryID <= 0 || pr.Number <= 0 {
		return nil, fmt.Errorf("alloc: a pull request is named by its repository's id and its number, not %+v", pr)
	}

	var out []JobSummary

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListPullRequestJobs(ctx, ledgerdb.ListPullRequestJobsParams{
			RepositoryID: pr.RepositoryID, Number: pr.Number, Since: since.UTC().Format(time.RFC3339Nano),
		})
		if err != nil {
			return fmt.Errorf("alloc: list a pull request's jobs: %w", err)
		}
		for i := range rows {
			r := &rows[i]
			// ITS OWN ONLY BY ITS PROVED IDS, which the query spells by provedIDs' rule.
			if r.ProvedRepositoryID != pr.RepositoryID {
				continue
			}
			out = append(out, JobSummary{LeaseID: r.LeaseID, Tier: r.Tier,
				Admission:   repositoryAdmission("", r.ProvedRepositoryID, r.ProvedOwnerID),
				WorkflowRef: r.WorkflowRef, JobName: r.JobName, GitHubRunID: r.GithubRunID, RunAttempt: r.RunAttempt,
				Result: r.Result, Conclusion: r.Conclusion, Disruption: r.Disruption, QueuedAt: r.QueuedAt,
				AssignedAt: r.AssignedAt, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, ResultAt: r.ResultAt,
				GitHubQueuedAt: r.GithubQueuedAt})
		}

		return nil
	})

	return out, err
}

// PullRequestComment is billet's record of its comment on one pull request: the comment GitHub
// said billet wrote (zero for none), the digest of the body written and when, and the digest of
// a body GitHub refused.
type PullRequestComment struct {
	CommentID   int64
	BodyHash    string
	WrittenAt   string
	RefusedHash string
}

// ReadPullRequestComment is billet's record of its comment on pr, and false where it holds none.
func (a *Allocator) ReadPullRequestComment(ctx context.Context, pr PullRequestRef) (PullRequestComment, bool, error) {
	var (
		out   PullRequestComment
		found bool
	)

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ReadPullRequestComment(ctx, ledgerdb.ReadPullRequestCommentParams{
			RepositoryID: pr.RepositoryID, Number: pr.Number,
		})
		if err != nil {
			return fmt.Errorf("alloc: read a pull request's comment: %w", err)
		}
		if len(rows) > 1 {
			return errors.New("alloc: a pull request holds two comment records")
		}
		if len(rows) == 1 {
			r := rows[0]
			out, found = PullRequestComment{CommentID: r.CommentID, BodyHash: r.BodyHash, WrittenAt: r.WrittenAt,
				RefusedHash: r.RefusedHash}, true
		}

		return nil
	})

	return out, found, err
}

// RecordPullRequestComment records the comment GitHub said billet wrote on pr, with the digest of
// the body written.
func (a *Allocator) RecordPullRequestComment(ctx context.Context, pr PullRequestRef, commentID int64,
	bodyHash string,
) error {
	if pr.RepositoryID <= 0 || pr.Number <= 0 || commentID <= 0 || bodyHash == "" {
		return fmt.Errorf("alloc: a comment is recorded on a pull request by its id and its body's digest, not %+v, "+
			"comment %d", pr, commentID)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).RecordPullRequestComment(ctx, ledgerdb.RecordPullRequestCommentParams{
			RepositoryID: pr.RepositoryID, Number: pr.Number, CommentID: commentID, BodyHash: bodyHash,
			WrittenAt: a.now().UTC().Format(time.RFC3339Nano),
		})
	})
}

// RecordPullRequestCommentRefused records the digest of a body GitHub refused for pr, which is
// not sent again.
func (a *Allocator) RecordPullRequestCommentRefused(ctx context.Context, pr PullRequestRef, bodyHash string) error {
	if pr.RepositoryID <= 0 || pr.Number <= 0 || bodyHash == "" {
		return fmt.Errorf("alloc: a refused body is recorded on a pull request by its digest, not %+v", pr)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).RecordPullRequestCommentRefused(ctx,
			ledgerdb.RecordPullRequestCommentRefusedParams{RepositoryID: pr.RepositoryID, Number: pr.Number,
				RefusedHash: bodyHash})
	})
}
