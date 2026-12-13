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
// repositories' runs are due, which of their jobs are their own, and billet's record of its one
// comment on each.

// PullRequestRef is a pull request by its base repository's id and GitHub's number for it.
type PullRequestRef struct {
	RepositoryID int64
	Number       int64
}

func (pr PullRequestRef) valid() error {
	if pr.RepositoryID <= 0 || pr.Number <= 0 {
		return fmt.Errorf("alloc: a pull request is named by its repository's id and its number, not %+v", pr)
	}

	return nil
}

// PullRequestsDue is the pull requests whose comment may be due at now: of their repository's own
// runs, with a job assigned at or after since, whose jobs or runs changed since their comment was
// last checked, and not before their next time; the newest first, at most limit. Which of their
// jobs are their own is PullRequestJobs'.
func (a *Allocator) PullRequestsDue(ctx context.Context, since, now time.Time, limit int) ([]PullRequestRef, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("alloc: a list of pull requests needs a positive limit, not %d", limit)
	}

	var out []PullRequestRef

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListPullRequestsDue(ctx, ledgerdb.ListPullRequestsDueParams{
			Since: ts(since), Now: ts(now), RowLimit: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list the pull requests whose comments are due: %w", err)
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
	if err := pr.valid(); err != nil {
		return nil, err
	}

	var out []JobSummary

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListPullRequestJobs(ctx, ledgerdb.ListPullRequestJobsParams{
			RepositoryID: pr.RepositoryID, Number: pr.Number, Since: ts(since),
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
			out = append(out, JobSummary{LeaseID: r.LeaseID, Tier: r.Tier, GitHubTarget: r.GithubTarget,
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
// said billet wrote (zero for none), the digest of the body written and when, when its jobs were
// last checked against it, the soonest it is looked at again, and when billet last asked GitHub to
// create it, empty once it recorded the comment.
type PullRequestComment struct {
	CommentID     int64
	BodyHash      string
	WrittenAt     string
	CheckedAt     string
	NextAt        string
	CreateAskedAt string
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
				CheckedAt: r.CheckedAt, NextAt: r.NextAt, CreateAskedAt: r.CreateAskedAt}, true
		}

		return nil
	})

	return out, found, err
}

// PullRequestBodyRefused reports whether GitHub refused the body whose digest is bodyHash for pr
// before.
func (a *Allocator) PullRequestBodyRefused(ctx context.Context, pr PullRequestRef, bodyHash string) (bool, error) {
	var n int64

	err := a.db.View(ctx, func(q querier) error {
		var err error
		n, err = state.ReadQueries(q).CountPullRequestBodyRefusals(ctx, ledgerdb.CountPullRequestBodyRefusalsParams{
			RepositoryID: pr.RepositoryID, Number: pr.Number, BodyHash: bodyHash,
		})
		if err != nil {
			return fmt.Errorf("alloc: read a pull request's refused bodies: %w", err)
		}

		return nil
	})

	return n > 0, err
}

// RecordPullRequestCommentChecked records pr's jobs checked against its comment at checked (the
// zero time keeps the last check) and the soonest it is looked at again.
func (a *Allocator) RecordPullRequestCommentChecked(ctx context.Context, pr PullRequestRef, checked, next time.Time,
) error {
	if err := pr.valid(); err != nil {
		return err
	}

	at := ""
	if !checked.IsZero() {
		at = ts(checked)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).RecordPullRequestCommentChecked(ctx, ledgerdb.RecordPullRequestCommentCheckedParams{
			RepositoryID: pr.RepositoryID, Number: pr.Number, CheckedAt: at, NextAt: ts(next),
		})
	})
}

// RecordPullRequestCommentCreateAsked records that billet is about to ask GitHub to create pr's
// comment. Written under the controller's fence BEFORE the create is sent, so a controller that
// lost its claim sends nothing, and a successor that finds this and no comment waits.
func (a *Allocator) RecordPullRequestCommentCreateAsked(ctx context.Context, pr PullRequestRef) error {
	if err := pr.valid(); err != nil {
		return err
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).RecordPullRequestCommentCreateAsked(ctx,
			ledgerdb.RecordPullRequestCommentCreateAskedParams{RepositoryID: pr.RepositoryID, Number: pr.Number,
				CreateAskedAt: ts(a.now())})
	})
}

// RecordPullRequestComment records the comment GitHub holds as billet's on pr, with the digest of
// its body, checked at checked and looked at again no sooner than next.
func (a *Allocator) RecordPullRequestComment(ctx context.Context, pr PullRequestRef, commentID int64,
	bodyHash string, checked, next time.Time,
) error {
	if err := pr.valid(); err != nil || commentID <= 0 || bodyHash == "" {
		return fmt.Errorf("alloc: a comment is recorded on a pull request by its id and its body's digest, not %+v, "+
			"comment %d", pr, commentID)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).RecordPullRequestComment(ctx, ledgerdb.RecordPullRequestCommentParams{
			RepositoryID: pr.RepositoryID, Number: pr.Number, CommentID: commentID, BodyHash: bodyHash,
			WrittenAt: ts(a.now()), CheckedAt: ts(checked), NextAt: ts(next),
		})
	})
}

// RecordPullRequestBodyRefused records a body GitHub refused for pr by its digest, which is not
// sent again, and pr checked at checked, in one transaction.
func (a *Allocator) RecordPullRequestBodyRefused(ctx context.Context, pr PullRequestRef, bodyHash string,
	checked, next time.Time,
) error {
	if err := pr.valid(); err != nil || bodyHash == "" {
		return fmt.Errorf("alloc: a refused body is recorded on a pull request by its digest, not %+v", pr)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		if err := q.RecordPullRequestBodyRefused(ctx, ledgerdb.RecordPullRequestBodyRefusedParams{
			RepositoryID: pr.RepositoryID, Number: pr.Number, BodyHash: bodyHash, RefusedAt: ts(a.now()),
		}); err != nil {
			return err
		}

		return q.RecordPullRequestCommentChecked(ctx, ledgerdb.RecordPullRequestCommentCheckedParams{
			RepositoryID: pr.RepositoryID, Number: pr.Number, CheckedAt: ts(checked), NextAt: ts(next),
		})
	})
}
