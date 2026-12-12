package alloc

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// scopeEntry is one part of a person's scope as the scoped reads ask for it: an owner's every
// repository, by the prefix "owner/", or one repository whole, each lower-cased.
type scopeEntry struct {
	prefix string
	whole  bool
}

// scopeEntries is owners and repositories as the scoped reads ask for them, a repository whose
// owner is listed whole left out, since its owner's read holds it.
func scopeEntries(owners, repos []string) []scopeEntry {
	whole := map[string]bool{}
	var out []scopeEntry
	for _, o := range owners {
		o = strings.ToLower(o)
		if o == "" || whole[o] {
			continue
		}
		whole[o] = true
		out = append(out, scopeEntry{prefix: o + "/"})
	}
	seen := map[string]bool{}
	for _, r := range repos {
		r = strings.ToLower(r)
		owner, _, ok := strings.Cut(r, "/")
		if !ok || whole[owner] || seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, scopeEntry{prefix: r, whole: true})
	}

	return out
}

func (e scopeEntry) wholeFlag() int64 {
	if e.whole {
		return 1
	}

	return 0
}

// ScopedJobFacts is JobFacts for the jobs of owners' repositories and of repos alone, each read
// to the same bound: what a person's statistics are counted from when the shared read of the
// window was cut, so neither their figures nor whether they are partial say anything of
// another's jobs. The bool is true when the person's own jobs in the window are more than the
// bound, in which case their oldest are the ones left out.
func (a *Allocator) ScopedJobFacts(ctx context.Context, from, until time.Time, owners, repos []string,
) ([]JobFact, bool, error) {
	return a.scopedJobFacts(ctx, from, until, owners, repos, jobWaitsLimit)
}

func (a *Allocator) scopedJobFacts(ctx context.Context, from, until time.Time, owners, repos []string, limit int,
) ([]JobFact, bool, error) {
	var out []JobFact

	partial := false

	err := a.db.View(ctx, func(q querier) error {
		byLease := map[string]bool{}
		for _, e := range scopeEntries(owners, repos) {
			rows, err := state.ReadQueries(q).ListScopedJobFacts(ctx, ledgerdb.ListScopedJobFactsParams{
				Since: ts(from), Until: ts(until), Prefix: e.prefix,
				PrefixLen: int64(utf8.RuneCountInString(e.prefix)), Whole: e.wholeFlag(), MaxRows: int64(limit) + 1,
			})
			if err != nil {
				return fmt.Errorf("alloc: list the jobs of a window in a scope: %w", err)
			}
			if len(rows) > limit {
				rows, partial = rows[:limit], true
			}
			for i := range rows {
				row := ledgerdb.ListJobFactsRow(rows[i])
				if byLease[row.LeaseID] {
					continue
				}
				byLease[row.LeaseID] = true
				out = append(out, jobFactOf(&row))
			}
		}

		return nil
	})
	if err != nil {
		return nil, false, err
	}

	// NEWEST FIRST AND TO THE BOUND, as the shared read is.
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.After(out[j].StartedAt)
		}

		return out[i].LeaseID > out[j].LeaseID
	})
	if len(out) > limit {
		out, partial = out[:limit], true
	}

	return out, partial, nil
}

// ScopedJobStateCounts is CountJobStates for the jobs of owners' repositories and of repos
// alone, each counted to the same bound, read when the shared count was cut, so a person's
// counts and whether they are partial are their own jobs'.
func (a *Allocator) ScopedJobStateCounts(ctx context.Context, from, until time.Time, owners, repos []string,
) ([]JobStateCount, bool, error) {
	var out []JobStateCount

	partial := false

	err := a.db.View(ctx, func(q querier) error {
		for _, e := range scopeEntries(owners, repos) {
			rows, err := state.ReadQueries(q).CountScopedJobStates(ctx, ledgerdb.CountScopedJobStatesParams{
				Since: ts(from), Until: ts(until), Prefix: e.prefix,
				PrefixLen: int64(utf8.RuneCountInString(e.prefix)), Whole: e.wholeFlag(),
				MaxRows: int64(jobWaitsLimit) + 1,
			})
			if err != nil {
				return fmt.Errorf("alloc: count the jobs of a window in a scope: %w", err)
			}
			var read int64
			for i := range rows {
				r := &rows[i]
				read += r.Jobs
				out = append(out, JobStateCount{Repo: r.Repo, Tier: r.Tier, Result: r.Result,
					Concluded: r.Concluded != 0, Started: r.Started != 0, Jobs: r.Jobs})
			}
			if read > int64(jobWaitsLimit) {
				partial = true
			}
		}

		return nil
	})

	return out, partial, err
}
