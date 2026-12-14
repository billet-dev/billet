package alloc

import (
	"context"
	"database/sql"
	"fmt"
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
func (a *Allocator) RecordRepositoryProof(ctx context.Context, repository string, runID, repositoryID,
	ownerID int64,
) (int64, error) {
	if repository == "" || runID <= 0 || repositoryID <= 0 || ownerID <= 0 {
		return 0, fmt.Errorf("alloc: a repository's proof needs its name, its run and both ids, not %q, run %d, "+
			"repository %d, owner %d", repository, runID, repositoryID, ownerID)
	}

	var bound int64

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		n, err := state.WriteQueries(tx).RecordRepositoryProof(ctx, ledgerdb.RecordRepositoryProofParams{
			RepositoryID: repositoryID, OwnerID: ownerID, RunID: runID, Repo: repository,
		})
		if err != nil {
			return fmt.Errorf("alloc: record the repository of run %d: %w", runID, err)
		}
		bound = n

		return nil
	})

	return bound, err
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
