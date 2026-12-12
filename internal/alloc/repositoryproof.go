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
// run it names now (#519): its repository as recorded, the run it started in or,
// before it started, the one it was assigned, and the tier whose App reads it.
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
// only where they were read from the record of the run the job names now, its run
// that started or, only while its lease is open with nothing started (no start, no
// end, no result), the one it was assigned: a job that started, ended or was answered
// with no run recorded names none, and a row whose run was recorded after its proof is
// unproved until that run is read. Never zero ids.
func (r JobRecord) ProvedRepository() (int64, int64, bool) {
	run := r.GitHubRunID
	if run <= 0 && r.StartedAt == "" && r.FinishedAt == "" && r.Result == "" {
		run = r.RunID
	}
	if run <= 0 || r.RepositoryRunID != run || r.RepositoryID <= 0 || r.OwnerID <= 0 {
		return 0, 0, false
	}

	return r.RepositoryID, r.OwnerID, true
}
