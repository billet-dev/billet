package alloc

import (
	"context"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// JobStateCount is how many jobs of one repository and tier were assigned in a window
// with one GitHub result, a lease's end recorded or not, and a start recorded or not:
// what a job's state is worded from, and nothing else.
type JobStateCount struct {
	Repo string
	// Admission is what a reader is admitted to the group by: its repository's ids
	// proved for its jobs' runs, and Repo (#519); a repository's proved and not yet
	// proved jobs are groups apart.
	Admission JobRepository
	Tier      string
	Result    string
	Concluded bool
	Started   bool
	Jobs      int64
}

// CountJobStates counts the jobs billet was assigned in [from, until), every
// repository's, by what their state is worded from, over as many jobs as the statistics
// read, and one more. The bool is true when the window held more than they read, in which
// case its oldest may be left out, so every count is at most the true one.
func (a *Allocator) CountJobStates(ctx context.Context, from, until time.Time) ([]JobStateCount, bool, error) {
	return a.countJobStates(ctx, from, until, jobWaitsLimit)
}

func (a *Allocator) countJobStates(ctx context.Context, from, until time.Time, limit int,
) ([]JobStateCount, bool, error) {
	var out []JobStateCount

	partial := false

	err := a.db.View(ctx, func(q querier) error {
		// ONE PAST THE BOUND, so a window of exactly the bound is not called partial. The
		// one past is counted with the rest: a count then holds one job more than the bound,
		// and is still at most the true one.
		rows, err := state.ReadQueries(q).CountJobStates(ctx, ledgerdb.CountJobStatesParams{
			Since: ts(from), Until: ts(until), MaxRows: int64(limit) + 1,
		})
		if err != nil {
			return fmt.Errorf("alloc: count the jobs of a window: %w", err)
		}

		var read int64

		out = make([]JobStateCount, 0, len(rows))
		for i := range rows {
			r := &rows[i]
			read += r.Jobs
			out = append(out, JobStateCount{Repo: r.Repo,
				Admission: repositoryAdmission(r.Repo, r.ProvedRepositoryID, r.ProvedOwnerID), Tier: r.Tier, Result: r.Result,
				Concluded: r.Concluded != 0, Started: r.Started != 0, Jobs: r.Jobs})
		}
		partial = read > int64(limit)

		return nil
	})

	return out, partial, err
}
