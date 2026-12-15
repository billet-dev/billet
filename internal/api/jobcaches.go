package api

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/webauth"
)

// maxCacheRepositories bounds the repositories a cache read lists, those with the most jobs.
const maxCacheRepositories = 20

// CacheKind is a cache a job's record names, as the API words it.
type CacheKind string

// The caches a job's record names, as the API words them.
const (
	CacheImage   CacheKind = "image"
	CacheActions CacheKind = "actions"
	CacheSticky  CacheKind = "sticky"
	CacheGit     CacheKind = "git"
	CacheBazel   CacheKind = "bazel"
	CacheGo      CacheKind = "go"
	CacheNpm     CacheKind = "npm"
)

// CacheOutcome is what a cache did for a job: any word the image, the Actions or a build cache is recorded
// in (internal/lease's ImageCaches, ActionsCaches and BuildCacheOutcomes, whose union a test holds this set
// to).
type CacheOutcome string

// What a cache did for a job.
const (
	OutcomeWarm        CacheOutcome = "warm"
	OutcomeCold        CacheOutcome = "cold"
	OutcomeUnavailable CacheOutcome = "unavailable"
	OutcomeUnused      CacheOutcome = "unused"
	OutcomeBypassed    CacheOutcome = "bypassed"
	OutcomeServed      CacheOutcome = "served"
	OutcomeSpliced     CacheOutcome = "spliced"
	OutcomeDisabled    CacheOutcome = "disabled"
	OutcomeOff         CacheOutcome = "off"
)

// cacheKinds is every cache, in the order an answer lists them.
var cacheKinds = []CacheKind{CacheImage, CacheActions, CacheSticky, CacheGit, CacheBazel, CacheGo, CacheNpm}

// OutcomeCount is how many jobs one cache did one thing for, in the node's words (warm, cold,
// unavailable, bypassed, disabled, unused; for the Actions cache served, spliced, off).
type OutcomeCount struct {
	Outcome CacheOutcome `json:"outcome"`
	Jobs    int          `json:"jobs"`
}

// CacheOutcomes is what one cache did for the jobs seen. Observed is how many jobs it said
// anything of; a job it said nothing of is not among them, never counted as a miss. Warm and
// Cold are those it found warm or cold (none for the Actions cache, which serves calls rather
// than restores a store).
type CacheOutcomes struct {
	Cache    CacheKind      `json:"cache"`
	Observed int            `json:"observed"`
	Warm     int            `json:"warm"`
	Cold     int            `json:"cold"`
	Outcomes []OutcomeCount `json:"outcomes"`
}

// RepositoryCache is what one cache found for one repository's jobs: warm or cold.
type RepositoryCache struct {
	Cache CacheKind `json:"cache"`
	Warm  int       `json:"warm"`
	Cold  int       `json:"cold"`
}

// RepositoryCaches is one repository's jobs and what each cache that found its store warm or
// cold did for them, a cache that did neither left out.
type RepositoryCaches struct {
	Repository string            `json:"repository"`
	Jobs       int               `json:"jobs"`
	Caches     []RepositoryCache `json:"caches"`
}

// JobCaches is what the caches did for the jobs the caller may see that started in a window.
type JobCaches struct {
	// Window is the window asked for, and Since and Until its ends, RFC 3339 in UTC.
	Window string `json:"window"`
	Since  string `json:"since"`
	Until  string `json:"until"`
	// Partial says the jobs you may see in the window are more than one read takes, so their oldest are left out.
	Partial bool `json:"partial"`
	// Jobs is how many jobs were seen.
	Jobs         int                `json:"jobs"`
	Caches       []CacheOutcomes    `json:"caches"`
	Repositories []RepositoryCaches `json:"repositories"`
}

var refuseCachesTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
	"too many requests for the caches just now; try again in a minute"}

// jobCaches answers what the caches did for the jobs the caller may see, from the statistics'
// shared read of the window, scoped after it as the statistics are.
func (a *API) jobCaches(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	q, err := readStatsQuery(r)
	if err != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, err.Error())

		return
	}
	if q.compare {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "the caches take no compare")

		return
	}
	if !a.trendsAsks.take(personKey(g)) {
		a.writeRefusal(w, refuseCachesTooMany)

		return
	}

	read, err := a.stats.read(r.Context(), q.window, q.span,
		func(ctx context.Context, since, until time.Time) ([]alloc.JobFact, bool, error) {
			return a.jobs.Facts(ctx, since, until)
		})
	switch {
	case r.Context().Err() != nil:
		return
	case err != nil:
		a.writeRefusal(w, refuseStatsUnreadable)

		return
	}

	// A WINDOW CUT BY EVERY REPOSITORY'S JOBS IS READ AGAIN AS THE CALLER'S OWN, so neither their
	// figures nor whether they are partial say anything of another's jobs.
	if read, err = ownRead(r.Context(), a.readScopeOf(g), read, a.stats.computing, a.jobs.ScopedFacts); err != nil {
		if r.Context().Err() == nil {
			a.writeRefusal(w, refuseStatsUnreadable)
		}

		return
	}

	select {
	case a.stats.computing <- struct{}{}:
	case <-r.Context().Done():
		return
	}

	out := func() JobCaches {
		defer func() { <-a.stats.computing }()

		return cachesOf(q.window, read, a.seenFacts(g, q, read))
	}()

	WriteJSON(w, http.StatusOK, out)
}

// factCaches is each cache's outcome for one job, by the API's name for the cache.
func factCaches(f *alloc.JobFact) map[CacheKind]string {
	c := f.Caches

	return map[CacheKind]string{
		CacheImage: string(c.ImageCache), CacheActions: string(c.ActionsCache), CacheSticky: string(c.Sticky),
		CacheGit: string(c.Git), CacheBazel: string(c.Bazel), CacheGo: string(c.Go), CacheNpm: string(c.Npm),
	}
}

// The outcomes that say a cache found its store warm or cold; every other word is something
// else (not used, turned off, could not reach its store), counted under its own name.
const (
	outcomeWarm = "warm"
	outcomeCold = "cold"
)

// cachesOf is what the caches did for the jobs seen, from a read.
func cachesOf(window string, read statsRead, seen []*alloc.JobFact) JobCaches {
	out := JobCaches{Window: window, Since: read.since.Format(time.RFC3339), Until: read.until.Format(time.RFC3339),
		Partial: read.partial, Jobs: len(seen), Caches: make([]CacheOutcomes, 0, len(cacheKinds)),
		Repositories: []RepositoryCaches{}}

	counts := map[CacheKind]map[string]int{}
	type warmCold struct{ warm, cold int }
	byRepo := map[string]map[CacheKind]*warmCold{}
	jobsOf := map[string]int{}
	for _, f := range seen {
		// ONE REPOSITORY WHATEVER ITS CASE: GitHub's names are case-insensitive, as a grant reads
		// them, and the history keeps whatever spelling a job came with.
		repo := strings.ToLower(f.Repo)
		jobsOf[repo]++
		for cache, outcome := range factCaches(f) {
			if outcome == "" {
				continue
			}
			if counts[cache] == nil {
				counts[cache] = map[string]int{}
			}
			counts[cache][outcome]++
			if outcome != outcomeWarm && outcome != outcomeCold {
				continue
			}
			if byRepo[repo] == nil {
				byRepo[repo] = map[CacheKind]*warmCold{}
			}
			wc := byRepo[repo][cache]
			if wc == nil {
				wc = &warmCold{}
				byRepo[repo][cache] = wc
			}
			if outcome == outcomeWarm {
				wc.warm++
			} else {
				wc.cold++
			}
		}
	}

	for _, cache := range cacheKinds {
		c := CacheOutcomes{Cache: cache, Outcomes: []OutcomeCount{}}
		for outcome, n := range counts[cache] {
			c.Observed += n
			c.Outcomes = append(c.Outcomes, OutcomeCount{Outcome: CacheOutcome(outcome), Jobs: n})
		}
		c.Warm, c.Cold = counts[cache][outcomeWarm], counts[cache][outcomeCold]
		sort.Slice(c.Outcomes, func(i, j int) bool {
			if c.Outcomes[i].Jobs != c.Outcomes[j].Jobs {
				return c.Outcomes[i].Jobs > c.Outcomes[j].Jobs
			}

			return c.Outcomes[i].Outcome < c.Outcomes[j].Outcome
		})
		out.Caches = append(out.Caches, c)
	}

	for repo, n := range jobsOf {
		rc := RepositoryCaches{Repository: repo, Jobs: n, Caches: []RepositoryCache{}}
		for _, cache := range cacheKinds {
			if wc := byRepo[repo][cache]; wc != nil {
				rc.Caches = append(rc.Caches, RepositoryCache{Cache: cache, Warm: wc.warm, Cold: wc.cold})
			}
		}
		out.Repositories = append(out.Repositories, rc)
	}
	sort.Slice(out.Repositories, func(i, j int) bool {
		a, b := out.Repositories[i], out.Repositories[j]
		if a.Jobs != b.Jobs {
			return a.Jobs > b.Jobs
		}

		return a.Repository < b.Repository
	})
	if len(out.Repositories) > maxCacheRepositories {
		out.Repositories = out.Repositories[:maxCacheRepositories]
	}

	return out
}
