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

const (
	// RunnerCompleted is a completion of GitHub's that named the lease's own runner.
	RunnerCompleted = "completed"
	// RunnerRemoved is a DELETE of the runner's id that GitHub accepted, which it refuses while the
	// runner has a job.
	RunnerRemoved = "removed"
)

// RunnerEnd is the proof that a lease's own runner is over. The zero value is no proof, which is
// never that the runner is working, nor that it is not.
type RunnerEnd struct {
	// Cause is RunnerCompleted or RunnerRemoved, and empty when nothing was proved.
	Cause string
	// RunnerID is GitHub's id of the runner, zero when the completion carried none.
	RunnerID int64
	At       time.Time
}

// Proved says the runner is over. A removal is GitHub's of one id, so one that names none is no proof.
func (e RunnerEnd) Proved() bool {
	return e.Cause == RunnerCompleted || e.Cause == RunnerRemoved && e.RunnerID > 0
}

// RecordRunnerEnd records that a lease's own runner is over, the first proof standing. A lease
// that is gone has nothing left to end, and is no error.
//
// ONLY FOR THE LEASE'S OWN RUNNER: a machine is ended on it. A completion matched by its request
// number says nothing of which runner it ran on, and a runner GitHub does not list was not
// necessarily removed.
func (a *Allocator) RecordRunnerEnd(ctx context.Context, leaseID, cause string, runnerID int64) error {
	if leaseID == "" || runnerID < 0 || !(RunnerEnd{Cause: cause, RunnerID: runnerID}).Proved() {
		return fmt.Errorf("alloc: a runner's end needs its lease and a proof, not %q of runner %d", cause, runnerID)
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := state.WriteQueries(tx).RecordLeaseRunnerEnd(ctx, ledgerdb.RecordLeaseRunnerEndParams{
			RunnerEnd: cause, RunnerEndID: runnerID, RunnerEndedAt: ts(a.now()), ID: leaseID,
		}); err != nil {
			return fmt.Errorf("alloc: record that the runner of lease %s is over: %w", leaseID, err)
		}

		return nil
	})
}

// RunnerEndOf reads the proof that a lease's own runner is over, the zero value when there is
// none, and ErrLeaseNotFound for a lease the ledger does not hold.
func (a *Allocator) RunnerEndOf(ctx context.Context, leaseID string) (RunnerEnd, error) {
	var out RunnerEnd

	err := a.db.View(ctx, func(q querier) error {
		row, err := state.ReadQueries(q).ReadLeaseRunnerEnd(ctx, leaseID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("alloc: %w: %s", ErrLeaseNotFound, leaseID)
		}

		if err != nil {
			return fmt.Errorf("alloc: read whether the runner of lease %s is over: %w", leaseID, err)
		}

		out = RunnerEnd{Cause: row.RunnerEnd, RunnerID: row.RunnerEndID, At: parseStamp(row.RunnerEndedAt)}

		return nil
	})

	return out, err
}
