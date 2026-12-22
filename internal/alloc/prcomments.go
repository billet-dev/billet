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

// PullRequestsDue is the pull requests whose comment may be due at now, in the order of their next
// time, at most limit: of their repository's own runs with a job assigned at or after since, and
// those whose comment is stale. Which of their jobs are their own is PullRequestJobs'.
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
		seen := map[PullRequestRef]bool{}
		for _, r := range rows {
			pr := PullRequestRef{RepositoryID: r.BaseRepositoryID, Number: r.Number}
			if !seen[pr] {
				seen[pr] = true
				out = append(out, pr)
			}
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
			out = append(out, JobSummary{LeaseID: r.LeaseID, Tier: r.Tier, GitHubTarget: r.RecordedTarget,
				Admission:   repositoryAdmission("", r.ProvedRepositoryID, r.ProvedOwnerID),
				WorkflowRef: r.WorkflowRef, JobName: r.JobName, GitHubRunID: r.GithubRunID, RunAttempt: r.RunAttempt,
				Result: r.Result, Conclusion: r.Conclusion, Disruption: r.Disruption, QueuedAt: r.QueuedAt,
				AssignedAt: r.AssignedAt, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, ResultAt: r.ResultAt,
				GitHubQueuedAt: r.GithubQueuedAt, GitHubStartedAt: r.GithubStartedAt})
		}

		return nil
	})

	return out, err
}

// CommentWriter is the App that writes a pull request's comment: its target's GitHub path and its
// App's id. A target's name can be renamed, and its App replaced under it; neither is this.
type CommentWriter struct {
	Path  string
	AppID int64
}

func (w CommentWriter) valid() bool { return w.Path != "" && w.AppID > 0 }

// PullRequestComment is billet's record of its comment on one pull request: the comment GitHub
// said billet wrote (zero for none), the digest of the body written and when, the App that wrote it
// or was asked to, the soonest it is looked at again, the stale and settled revisions, and when
// billet last asked GitHub to create it, empty once answered.
type PullRequestComment struct {
	CommentID       int64
	BodyHash        string
	WrittenAt       string
	Writer          CommentWriter
	NextAt          string
	StaleRevision   int64
	SettledRevision int64
	CreateAskedAt   string
}

// Stale reports whether a later read of a run its pull request was listed by has not been settled.
func (c PullRequestComment) Stale() bool { return c.StaleRevision > c.SettledRevision }

// EnsurePullRequestComment makes pr's comment row where there is none, before its jobs are first
// read, so a run's read racing that first look raises a revision the look did not read.
func (a *Allocator) EnsurePullRequestComment(ctx context.Context, pr PullRequestRef) error {
	if err := pr.valid(); err != nil {
		return err
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).EnsurePullRequestComment(ctx, ledgerdb.EnsurePullRequestCommentParams{
			RepositoryID: pr.RepositoryID, Number: pr.Number,
		})
	})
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
				Writer: CommentWriter{Path: r.TargetPath, AppID: r.AppID}, NextAt: r.NextAt,
				StaleRevision: r.StaleRevision, SettledRevision: r.SettledRevision, CreateAskedAt: r.CreateAskedAt}, true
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

// RecordPullRequestCommentNext records the soonest pr is looked at again, and, where settle, that its
// comment was rendered and says what it should up to seen, the stale revision read before its jobs:
// a later read of a run, which raised it since, keeps it stale.
func (a *Allocator) RecordPullRequestCommentNext(ctx context.Context, pr PullRequestRef, next time.Time,
	settle bool, seen int64,
) error {
	if err := pr.valid(); err != nil {
		return err
	}

	var flag int64
	if settle {
		flag = 1
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).RecordPullRequestCommentNext(ctx, ledgerdb.RecordPullRequestCommentNextParams{
			RepositoryID: pr.RepositoryID, Number: pr.Number, NextAt: ts(next), Settle: flag, Seen: seen,
		})
	})
}

// RecordPullRequestCommentCreateAsked records that billet asks GitHub, at at, to create pr's
// comment through writer. Written under the controller's fence BEFORE the create is sent, so a
// controller that lost its claim sends nothing, and a successor that finds this and no comment
// waits, and finds it through the same App.
func (a *Allocator) RecordPullRequestCommentCreateAsked(ctx context.Context, pr PullRequestRef, at time.Time,
	writer CommentWriter,
) error {
	if err := pr.valid(); err != nil || !writer.valid() {
		return fmt.Errorf("alloc: a create is asked on a pull request through one App, not %+v by %+v", pr, writer)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).RecordPullRequestCommentCreateAsked(ctx,
			ledgerdb.RecordPullRequestCommentCreateAskedParams{RepositoryID: pr.RepositoryID, Number: pr.Number,
				CreateAskedAt: ts(at), TargetPath: writer.Path, AppID: writer.AppID})
	})
}

// RecordPullRequestComment records the comment GitHub holds as billet's on pr, written by writer,
// with the digest of its body, settled up to seen and looked at again no sooner than next.
func (a *Allocator) RecordPullRequestComment(ctx context.Context, pr PullRequestRef, commentID int64,
	bodyHash string, writer CommentWriter, next time.Time, seen int64,
) error {
	if err := pr.valid(); err != nil || commentID <= 0 || bodyHash == "" || !writer.valid() {
		return fmt.Errorf("alloc: a comment is recorded on a pull request by its id, its body's digest and its "+
			"App, not %+v, comment %d, by %+v", pr, commentID, writer)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).RecordPullRequestComment(ctx, ledgerdb.RecordPullRequestCommentParams{
			RepositoryID: pr.RepositoryID, Number: pr.Number, CommentID: commentID, BodyHash: bodyHash,
			WrittenAt: ts(a.now()), TargetPath: writer.Path, AppID: writer.AppID, NextAt: ts(next), Seen: seen,
		})
	})
}

// RecordPullRequestBodyRefused records a body GitHub refused for pr by its digest, which is not
// sent again, its comment settled up to seen until next, and no create left to wait on, in one
// transaction.
func (a *Allocator) RecordPullRequestBodyRefused(ctx context.Context, pr PullRequestRef, bodyHash string,
	next time.Time, seen int64,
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
		if err := q.RecordPullRequestCommentNext(ctx, ledgerdb.RecordPullRequestCommentNextParams{
			RepositoryID: pr.RepositoryID, Number: pr.Number, NextAt: ts(next), Settle: 1, Seen: seen,
		}); err != nil {
			return err
		}

		return q.ClearPullRequestCommentCreateAsked(ctx, ledgerdb.ClearPullRequestCommentCreateAskedParams{
			RepositoryID: pr.RepositoryID, Number: pr.Number,
		})
	})
}

// RecordPullRequestCommentFound records billet's comment on pr found on GitHub, written by writer, before
// it is edited: its id and App, its digest unknown so the next look reads GitHub again, its last write
// time and any create asked kept until a write is confirmed.
func (a *Allocator) RecordPullRequestCommentFound(ctx context.Context, pr PullRequestRef, commentID int64,
	writer CommentWriter,
) error {
	if err := pr.valid(); err != nil || commentID <= 0 || !writer.valid() {
		return fmt.Errorf("alloc: a comment found is recorded on a pull request by its id and its App, not %+v, "+
			"comment %d, by %+v", pr, commentID, writer)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).RecordPullRequestCommentFound(ctx, ledgerdb.RecordPullRequestCommentFoundParams{
			RepositoryID: pr.RepositoryID, Number: pr.Number, CommentID: commentID, TargetPath: writer.Path,
			AppID: writer.AppID,
		})
	})
}

// ForgetPullRequestComment records billet's comment on pr confirmed absent: no comment of billet's was
// found, so its id, digest, write time, App and any create asked go together.
func (a *Allocator) ForgetPullRequestComment(ctx context.Context, pr PullRequestRef) error {
	if err := pr.valid(); err != nil {
		return err
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		return state.WriteQueries(tx).ForgetPullRequestComment(ctx,
			ledgerdb.ForgetPullRequestCommentParams{RepositoryID: pr.RepositoryID, Number: pr.Number})
	})
}
