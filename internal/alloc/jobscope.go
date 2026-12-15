package alloc

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// The names a scoped read asks for: a GitHub owner, which holds no pattern character, and a
// repository as GitHub names one, each lower-cased. A name outside them can name no job a grant
// sees (webauth.Scope.Sees), and is not asked for.
var (
	scopeOwner      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	scopeRepository = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*/[a-z0-9._-]+$`)
)

// ReadScope is what a scoped read reads: the owners seen whole and the single repositories by
// GitHub's ids (#519), each read's jobs proved for their runs, so a repository renamed since its jobs
// ran, which recorded them under its old name, is read whole by its id; and by name, the jobs never
// proved alone, which only the names a reader may be shown such a job by should be. Each read applies
// its proof before its bound, so a job the reader is not shown takes no place of one they are.
type ReadScope struct {
	Owners, Repos           []string
	OwnerIDs, RepositoryIDs []int64
}

// scopeEntry is one part of a person's scope as the scoped reads ask for it: an owner's every
// repository or one repository whole, by name or by GitHub's id.
type scopeEntry struct {
	owner        string
	repo         string
	ownerID      int64
	repositoryID int64
}

// scopeEntries is owners and repositories as the scoped reads ask for them, lower-cased, each
// once, a repository whose owner is listed whole left out, since its owner's read holds it.
func scopeEntries(s ReadScope) []scopeEntry {
	owners, repos := s.Owners, s.Repos
	whole := map[string]bool{}
	var out []scopeEntry
	for _, o := range owners {
		o = strings.ToLower(o)
		if !scopeOwner.MatchString(o) || whole[o] {
			continue
		}
		whole[o] = true
		out = append(out, scopeEntry{owner: o})
	}
	seen := map[string]bool{}
	for _, r := range repos {
		r = strings.ToLower(r)
		owner, _, _ := strings.Cut(r, "/")
		if !scopeRepository.MatchString(r) || whole[owner] || seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, scopeEntry{repo: r})
	}
	// AND BY GITHUB'S IDS, each once; a positive id only.
	ids := map[[2]int64]bool{}
	for _, id := range s.OwnerIDs {
		if id > 0 && !ids[[2]int64{id, 0}] {
			ids[[2]int64{id, 0}] = true
			out = append(out, scopeEntry{ownerID: id})
		}
	}
	for _, id := range s.RepositoryIDs {
		if id > 0 && !ids[[2]int64{0, id}] {
			ids[[2]int64{0, id}] = true
			out = append(out, scopeEntry{repositoryID: id})
		}
	}

	return out
}

// ownerPatterns are what an owner's queries match its every repository by, and exclude a name
// with a path past its repository by, in that order.
func ownerPatterns(owner string) (string, string) {
	return owner + "/_%", owner + "/%/%"
}

// newest keeps the newest limit of kept and more, by its order, each lease once, and says
// whether there were more than limit. It sorts and cuts as it goes, so a scope of many entries
// holds at most limit and one entry's read at a time.
func newest[T any](kept, more []T, limit int, lease func(*T) string, after func(a, b *T) bool) ([]T, bool) {
	seen := make(map[string]bool, len(kept))
	for i := range kept {
		seen[lease(&kept[i])] = true
	}
	for i := range more {
		if l := lease(&more[i]); !seen[l] {
			seen[l] = true
			kept = append(kept, more[i])
		}
	}
	sort.Slice(kept, func(i, j int) bool { return after(&kept[i], &kept[j]) })
	if len(kept) > limit {
		cut := make([]T, limit)
		copy(cut, kept)

		return cut, true
	}

	return kept, false
}

// ScopedJobFacts is JobFacts for the jobs of owners' repositories and of repos alone, read to
// one bound across them: what a person's statistics are counted from when the shared read of the
// window was cut, so neither their figures nor whether they are partial say anything of
// another's jobs. The bool is true when the person's own jobs in the window are more than the
// bound, in which case their oldest are the ones left out.
func (a *Allocator) ScopedJobFacts(ctx context.Context, from, until time.Time, scope ReadScope,
) ([]JobFact, bool, error) {
	return a.scopedJobFacts(ctx, from, until, scope, jobWaitsLimit)
}

func (a *Allocator) scopedJobFacts(ctx context.Context, from, until time.Time, scope ReadScope, limit int,
) ([]JobFact, bool, error) {
	var (
		kept    []JobFact
		partial bool
	)

	byLease := func(f *JobFact) string { return f.LeaseID }
	newer := func(x, y *JobFact) bool {
		if !x.StartedAt.Equal(y.StartedAt) {
			return x.StartedAt.After(y.StartedAt)
		}

		return x.LeaseID > y.LeaseID
	}

	// ONE SNAPSHOT FOR EVERY READ OF THE SCOPE: a job proved between two of them would be read by
	// neither, or by both under the bound, on an engine whose reads see each commit.
	err := a.db.ViewSnapshot(ctx, func(q querier) error {
		reads := state.ReadQueries(q)
		for _, e := range scopeEntries(scope) {
			if err := ctx.Err(); err != nil {
				return err
			}
			var rows []ledgerdb.ListJobFactsRow
			switch {
			case e.ownerID > 0:
				got, err := reads.ListJobFactsOfOwnerID(ctx, ledgerdb.ListJobFactsOfOwnerIDParams{OwnerID: e.ownerID,
					Since: ts(from), Until: ts(until), MaxRows: int64(limit) + 1})
				if err != nil {
					return fmt.Errorf("alloc: list an owner's jobs of a window by its id: %w", err)
				}
				for i := range got {
					rows = append(rows, ledgerdb.ListJobFactsRow(got[i]))
				}
			case e.repositoryID > 0:
				got, err := reads.ListJobFactsOfRepositoryID(ctx, ledgerdb.ListJobFactsOfRepositoryIDParams{
					RepositoryID: e.repositoryID, Since: ts(from), Until: ts(until), MaxRows: int64(limit) + 1})
				if err != nil {
					return fmt.Errorf("alloc: list a repository's jobs of a window by its id: %w", err)
				}
				for i := range got {
					rows = append(rows, ledgerdb.ListJobFactsRow(got[i]))
				}
			case e.owner != "":
				prefix, nested := ownerPatterns(e.owner)
				got, err := reads.ListJobFactsOfOwner(ctx, ledgerdb.ListJobFactsOfOwnerParams{Since: ts(from),
					Until: ts(until), OwnerPrefix: prefix, Nested: nested, MaxRows: int64(limit) + 1})
				if err != nil {
					return fmt.Errorf("alloc: list an owner's jobs of a window: %w", err)
				}
				for i := range got {
					rows = append(rows, ledgerdb.ListJobFactsRow(got[i]))
				}
			default:
				got, err := reads.ListJobFactsOfRepository(ctx, ledgerdb.ListJobFactsOfRepositoryParams{Since: ts(from),
					Until: ts(until), Repo: e.repo, MaxRows: int64(limit) + 1})
				if err != nil {
					return fmt.Errorf("alloc: list a repository's jobs of a window: %w", err)
				}
				for i := range got {
					rows = append(rows, ledgerdb.ListJobFactsRow(got[i]))
				}
			}
			more := make([]JobFact, 0, len(rows))
			for i := range rows {
				more = append(more, jobFactOf(&rows[i]))
			}
			var cut bool
			kept, cut = newest(kept, more, limit, byLease, newer)
			partial = partial || cut
		}

		return nil
	})
	if err != nil {
		return nil, false, err
	}

	return kept, partial, nil
}

// countedJob is one job as the scoped counts read it, before it is grouped.
type countedJob struct {
	lease, queuedAt string
	count           JobStateCount
}

// ScopedJobStateCounts is CountJobStates for the jobs of owners' repositories and of repos
// alone, read to one bound across them and grouped after it, read when the shared count was cut,
// so a person's counts and whether they are partial are their own jobs'.
func (a *Allocator) ScopedJobStateCounts(ctx context.Context, from, until time.Time, scope ReadScope,
) ([]JobStateCount, bool, error) {
	return a.scopedJobStateCounts(ctx, from, until, scope, jobWaitsLimit)
}

func (a *Allocator) scopedJobStateCounts(ctx context.Context, from, until time.Time, scope ReadScope, limit int,
) ([]JobStateCount, bool, error) {
	var (
		kept    []countedJob
		partial bool
	)

	byLease := func(c *countedJob) string { return c.lease }
	newer := func(x, y *countedJob) bool {
		if x.queuedAt != y.queuedAt {
			return x.queuedAt > y.queuedAt
		}

		return x.lease > y.lease
	}
	of := func(lease, queuedAt, repo string, repositoryID, ownerID int64, tier, result string, concluded,
		started int64,
	) countedJob {
		return countedJob{lease: lease, queuedAt: queuedAt, count: JobStateCount{Repo: repo,
			Admission: repositoryAdmission(repo, repositoryID, ownerID), Tier: tier, Result: result,
			Concluded: concluded != 0, Started: started != 0, Jobs: 1}}
	}

	// ONE SNAPSHOT FOR EVERY READ OF THE SCOPE: a job proved between two of them would be read by
	// neither, or by both under the bound, on an engine whose reads see each commit.
	err := a.db.ViewSnapshot(ctx, func(q querier) error {
		reads := state.ReadQueries(q)
		for _, e := range scopeEntries(scope) {
			if err := ctx.Err(); err != nil {
				return err
			}
			var more []countedJob
			switch {
			case e.ownerID > 0:
				got, err := reads.ListCountedJobsOfOwnerID(ctx, ledgerdb.ListCountedJobsOfOwnerIDParams{
					OwnerID: e.ownerID, Since: ts(from), Until: ts(until), MaxRows: int64(limit) + 1})
				if err != nil {
					return fmt.Errorf("alloc: list an owner's counted jobs of a window by its id: %w", err)
				}
				for i := range got {
					r := &got[i]
					more = append(more, of(r.LeaseID, r.QueuedAt, r.Repo, r.ProvedRepositoryID, r.ProvedOwnerID, r.Tier,
						r.Result, r.Concluded, r.Started))
				}
			case e.repositoryID > 0:
				got, err := reads.ListCountedJobsOfRepositoryID(ctx, ledgerdb.ListCountedJobsOfRepositoryIDParams{
					RepositoryID: e.repositoryID, Since: ts(from), Until: ts(until), MaxRows: int64(limit) + 1})
				if err != nil {
					return fmt.Errorf("alloc: list a repository's counted jobs of a window by its id: %w", err)
				}
				for i := range got {
					r := &got[i]
					more = append(more, of(r.LeaseID, r.QueuedAt, r.Repo, r.ProvedRepositoryID, r.ProvedOwnerID, r.Tier,
						r.Result, r.Concluded, r.Started))
				}
			case e.owner != "":
				prefix, nested := ownerPatterns(e.owner)
				got, err := reads.ListCountedJobsOfOwner(ctx, ledgerdb.ListCountedJobsOfOwnerParams{Since: ts(from),
					Until: ts(until), OwnerPrefix: prefix, Nested: nested, MaxRows: int64(limit) + 1})
				if err != nil {
					return fmt.Errorf("alloc: list an owner's counted jobs of a window: %w", err)
				}
				for i := range got {
					r := &got[i]
					more = append(more, of(r.LeaseID, r.QueuedAt, r.Repo, r.ProvedRepositoryID, r.ProvedOwnerID, r.Tier,
						r.Result, r.Concluded, r.Started))
				}
			default:
				got, err := reads.ListCountedJobsOfRepository(ctx, ledgerdb.ListCountedJobsOfRepositoryParams{
					Since: ts(from), Until: ts(until), Repo: e.repo, MaxRows: int64(limit) + 1})
				if err != nil {
					return fmt.Errorf("alloc: list a repository's counted jobs of a window: %w", err)
				}
				for i := range got {
					r := &got[i]
					more = append(more, of(r.LeaseID, r.QueuedAt, r.Repo, r.ProvedRepositoryID, r.ProvedOwnerID, r.Tier,
						r.Result, r.Concluded, r.Started))
				}
			}
			var cut bool
			kept, cut = newest(kept, more, limit, byLease, newer)
			partial = partial || cut
		}

		return nil
	})
	if err != nil {
		return nil, false, err
	}

	// GROUPED AFTER THE BOUND, as CountJobStates groups its rows.
	type key struct {
		repo               string
		admission          RepositoryIDs
		tier, result       string
		concluded, started bool
	}
	groups := map[key]*JobStateCount{}
	var order []key
	for i := range kept {
		c := kept[i].count
		k := key{c.Repo, c.Admission.IDs, c.Tier, c.Result, c.Concluded, c.Started}
		if g := groups[k]; g != nil {
			g.Jobs++

			continue
		}
		cc := c
		groups[k] = &cc
		order = append(order, k)
	}
	out := make([]JobStateCount, 0, len(order))
	for _, k := range order {
		out = append(out, *groups[k])
	}

	return out, partial, nil
}
