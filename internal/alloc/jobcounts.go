package alloc

import (
	"context"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// jobCountGroups is the most groups one count of a window reads: a repository, a tier,
// a result and two flags each, which a deployment's own repositories and tiers bound.
const jobCountGroups = 20_000

// JobStateCount is how many jobs of one repository and tier were assigned in a window
// with one GitHub result, a lease's end recorded or not, and a start recorded or not:
// what a job's state is worded from, and nothing else.
type JobStateCount struct {
	Repo      string
	Tier      string
	Result    string
	Concluded bool
	Started   bool
	Jobs      int64
}

// CountJobStates counts the jobs billet was assigned in [from, until), every
// repository's, by what their state is worded from. The bool is true when the window
// held more groups than one count reads, in which case some are left out.
func (a *Allocator) CountJobStates(ctx context.Context, from, until time.Time) ([]JobStateCount, bool, error) {
	return a.countJobStates(ctx, from, until, jobCountGroups)
}

func (a *Allocator) countJobStates(ctx context.Context, from, until time.Time, limit int,
) ([]JobStateCount, bool, error) {
	var out []JobStateCount

	partial := false

	err := a.db.View(ctx, func(q querier) error {
		// ONE PAST THE BOUND, so a window of exactly the bound is not called partial.
		rows, err := state.ReadQueries(q).CountJobStates(ctx, ledgerdb.CountJobStatesParams{
			Since: ts(from), Until: ts(until), MaxRows: int64(limit) + 1,
		})
		if err != nil {
			return fmt.Errorf("alloc: count the jobs of a window: %w", err)
		}

		if len(rows) > limit {
			rows, partial = rows[:limit], true
		}

		out = make([]JobStateCount, 0, len(rows))
		for i := range rows {
			r := &rows[i]
			out = append(out, JobStateCount{Repo: r.Repo, Tier: r.Tier, Result: r.Result,
				Concluded: r.Concluded != 0, Started: r.Started != 0, Jobs: r.Jobs})
		}

		return nil
	})

	return out, partial, err
}
