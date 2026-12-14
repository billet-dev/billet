package alloc

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// AwaitingRepositoryProof is a job whose repository's ids are not proved for the
// run it names now (#519): its repository as recorded, the run it started in, and
// the tier whose App reads it.
type AwaitingRepositoryProof struct {
	LeaseID    string
	Tier       string
	Repository string
	RunID      int64
	Cursor     RepositoryProofCursor
}

// RepositoryProofCursor is where a page of jobs awaiting a repository's proof
// continues: the assignment time and lease of the last job of the page before.
// The zero cursor is the newest job.
type RepositoryProofCursor struct {
	queuedAt, leaseID string
}

// Zero says the cursor is the newest job.
func (c RepositoryProofCursor) Zero() bool { return c.queuedAt == "" }

// JobsAwaitingRepositoryProof reads one page of the jobs assigned in [since,
// until] whose repository's ids are not proved for the run they name now, newest
// assignment first, after the cursor, at most limit of them
// (ListJobsAwaitingRepositoryProof).
func (a *Allocator) JobsAwaitingRepositoryProof(ctx context.Context, since, until time.Time,
	after RepositoryProofCursor, limit int,
) ([]AwaitingRepositoryProof, error) {
	upto := ts(until)
	if !after.Zero() {
		upto = after.queuedAt
	}

	var out []AwaitingRepositoryProof

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListJobsAwaitingRepositoryProof(ctx,
			ledgerdb.ListJobsAwaitingRepositoryProofParams{
				Since: ts(since), Upto: upto, AfterQueuedAt: after.queuedAt, AfterLease: after.leaseID,
				MaxRows: int64(limit),
			})
		if err != nil {
			return fmt.Errorf("alloc: list jobs awaiting their repository's proof: %w", err)
		}

		out = make([]AwaitingRepositoryProof, 0, len(rows))
		for i := range rows {
			r := &rows[i]
			out = append(out, AwaitingRepositoryProof{LeaseID: r.LeaseID, Tier: r.Tier, Repository: r.Repo,
				RunID: r.Run, Cursor: RepositoryProofCursor{queuedAt: r.QueuedAt, leaseID: r.LeaseID}})
		}

		return nil
	})

	return out, err
}

// RecordRepositoryProof records GitHub's ids for the repository and owner of
// every job of one run under one repository name, as GitHub's record of the run,
// read by its id under that name, gave them, and says how many jobs it bound
// (RecordRepositoryProof). Ids that are not positive are never recorded: zero is
// unrecorded, and a reader is never admitted by it.
//
// AND THE RUN'S PULL REQUESTS, as the same record listed them (#519), in the same transaction: a
// list read is recorded with its read, so a run read listing none has a read and no pull request;
// a list not read records nothing of the run's pull requests, which a reader takes as not read,
// never as none. A list that is not one billet records is not recorded, and proves the ids all
// the same.
func (a *Allocator) RecordRepositoryProof(ctx context.Context, repository string, runID, repositoryID,
	ownerID int64, pulls RunPullRequests,
) (int64, error) {
	if repository == "" || runID <= 0 || repositoryID <= 0 || ownerID <= 0 {
		return 0, fmt.Errorf("alloc: a repository's proof needs its name, its run and both ids, not %q, run %d, "+
			"repository %d, owner %d", repository, runID, repositoryID, ownerID)
	}

	packed, rows, listed := pulls.pack()

	var bound int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		n, err := q.RecordRepositoryProof(ctx, ledgerdb.RecordRepositoryProofParams{
			RepositoryID: repositoryID, OwnerID: ownerID, RunID: runID, Repo: repository,
		})
		if err != nil {
			return fmt.Errorf("alloc: record the repository of run %d: %w", runID, err)
		}
		bound = n

		if !listed {
			return nil
		}
		if err := q.RecordRunPullRequestRead(ctx, ledgerdb.RecordRunPullRequestReadParams{
			RepositoryID: repositoryID, RunID: runID, ReadAt: ts(a.now()),
		}); err != nil {
			return fmt.Errorf("alloc: record run %d's pull requests read: %w", runID, err)
		}
		// A READ WHOLE REPLACES WHAT THE LAST ONE LISTED: a pull request the run no longer lists is
		// no longer its, and a list not read (above) leaves the last one standing. Every comment of a
		// pull request it listed is looked at again first, since one it no longer lists may have no
		// job left to make it due.
		if err := q.MarkRunPullRequestCommentsStale(ctx, ledgerdb.MarkRunPullRequestCommentsStaleParams{
			RepositoryID: repositoryID, RunID: runID,
		}); err != nil {
			return fmt.Errorf("alloc: mark run %d's pull requests' comments: %w", runID, err)
		}
		if err := q.ClearRunPullRequests(ctx, ledgerdb.ClearRunPullRequestsParams{
			RepositoryID: repositoryID, RunID: runID,
		}); err != nil {
			return fmt.Errorf("alloc: clear run %d's pull requests: %w", runID, err)
		}
		if rows == 0 {
			return nil
		}
		if err := q.RecordRunPullRequests(ctx, ledgerdb.RecordRunPullRequestsParams{
			RepositoryID: repositoryID, RunID: runID, Packed: packed, RowCount: int64(rows),
		}); err != nil {
			return fmt.Errorf("alloc: record run %d's pull requests: %w", runID, err)
		}

		return nil
	})

	return bound, err
}

// RunPullRequests is what a run's record listed of its pull requests (#519), and whether that
// list was read at all. The zero value is a list not read.
type RunPullRequests struct {
	Read bool
	List []RunPullRequest
}

// RunPullRequest is one pull request a run's record listed: GitHub's number for it and its base
// repository's id.
type RunPullRequest struct {
	Number           int64
	BaseRepositoryID int64
}

// maxRunPullRequests is the most of a run's pull requests one statement records.
const maxRunPullRequests = 64

// pack is the list as RecordRunPullRequests takes it, fixed-width records of each number and
// base repository id, 19 zero-padded digits each; and whether it is one to record: read, at most
// maxRunPullRequests, each positive.
func (p RunPullRequests) pack() (string, int, bool) {
	if !p.Read || len(p.List) > maxRunPullRequests {
		return "", 0, false
	}

	var b strings.Builder
	for _, pr := range p.List {
		if pr.Number <= 0 || pr.BaseRepositoryID <= 0 {
			return "", 0, false
		}
		fmt.Fprintf(&b, "%019d%019d", pr.Number, pr.BaseRepositoryID)
	}

	return b.String(), len(p.List), true
}

// ProvedRepository is GitHub's ids for the job's repository and its owner, and true,
// only where they were read from the record of the run the job names now, the one
// GitHub said it started in: a job with no run recorded names none (its assignment
// may not be the job it ran), and a row whose run was recorded after its proof is
// unproved until that run is read. Never zero ids.
func (r JobRecord) ProvedRepository() (int64, int64, bool) {
	ids := provedIDs(r.RepositoryID, r.OwnerID, r.RepositoryRunID, r.GitHubRunID)

	return ids.RepositoryID, ids.OwnerID, ids != (RepositoryIDs{})
}

// RepositoryIDs is GitHub's ids for a job's repository and its owner, proved for
// the run the job names now (#519). The zero value is a job not proved.
type RepositoryIDs struct{ RepositoryID, OwnerID int64 }

// JobRepository is what a job's history is admitted to a reader by: GitHub's ids
// for its repository, proved for its run, and the name it recorded, which admits
// nothing on its own (a name is given to another repository once its holder is
// renamed or deleted) and is read only for a job not proved.
type JobRepository struct {
	Name string
	IDs  RepositoryIDs
}

// Repository is what the job's history is admitted by.
func (r JobRecord) Repository() JobRepository {
	return JobRepository{Name: r.Repo, IDs: provedIDs(r.RepositoryID, r.OwnerID, r.RepositoryRunID, r.GitHubRunID)}
}

// repositoryAdmission is what a row read with the queries' proved ids is admitted by: its
// recorded name and the ids the statement proved by provedIDs' rule, spelled
// there as its proved_repository_id and proved_owner_id (#519).
func repositoryAdmission(repo string, provedRepositoryID, provedOwnerID int64) JobRepository {
	if provedRepositoryID <= 0 || provedOwnerID <= 0 {
		return JobRepository{Name: repo}
	}

	return JobRepository{Name: repo, IDs: RepositoryIDs{RepositoryID: provedRepositoryID, OwnerID: provedOwnerID}}
}

// provedIDs is the one rule a job's repository ids are proved by: read from the
// record of the run the job names now, its positive github_run_id, and each id
// positive; anything else is the zero RepositoryIDs.
func provedIDs(repositoryID, ownerID, repositoryRunID, githubRunID int64) RepositoryIDs {
	if githubRunID <= 0 || repositoryRunID != githubRunID || repositoryID <= 0 || ownerID <= 0 {
		return RepositoryIDs{}
	}

	return RepositoryIDs{RepositoryID: repositoryID, OwnerID: ownerID}
}
