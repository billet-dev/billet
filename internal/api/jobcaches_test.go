package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
)

const cachesPath = "/api/v1/jobs/caches"

func cachesOf(t *testing.T, code int, body []byte) api.JobCaches {
	t.Helper()

	var c api.JobCaches
	if err := json.Unmarshal(body, &c); err != nil || code != http.StatusOK {
		t.Fatalf("%d %v %s", code, err, body)
	}

	return c
}

func withGit(f alloc.JobFact, git alloc.BuildCache) alloc.JobFact {
	f.Caches.Git = git

	return f
}

func withCaches(f alloc.JobFact, image alloc.ImageCache, actions alloc.ActionsCache, sticky alloc.BuildCache) alloc.JobFact {
	f.Caches = alloc.CacheObservation{ImageCache: image, ActionsCache: actions,
		BuildCaches: alloc.BuildCaches{Sticky: sticky}}

	return f
}

// WHAT THE CACHES DID IS COUNTED FOR THE JOBS THE CALLER MAY SEE (#519 phase 5): each cache's
// outcomes by the node's own words, a job a cache said nothing of left out rather than counted
// a miss, and each repository's warm and cold restores; another's repository is never counted.
func TestTheCachesAreCountedForTheJobsTheCallerMaySee(t *testing.T) {
	t.Parallel()

	at := now.Add(-time.Hour)
	jobs := &fakeJobs{facts: []alloc.JobFact{
		withCaches(startedAt(1, "acme/api", at, time.Second, time.Minute, "succeeded"),
			alloc.ImageCacheWarm, alloc.ActionsCacheServed, alloc.BuildCacheWarm),
		withCaches(startedAt(2, "acme/api", at, time.Second, time.Minute, "succeeded"),
			alloc.ImageCacheWarm, alloc.ActionsCacheServed, alloc.BuildCacheCold),
		withGit(withCaches(startedAt(3, "acme/web", at, time.Second, time.Minute, "succeeded"),
			alloc.ImageCacheCold, alloc.ActionsCacheUnavailable, ""), alloc.BuildCacheWarm),
		// ONE REPOSITORY WHATEVER ITS CASE, as the grant reads it.
		withCaches(startedAt(4, "Acme/Web", at, time.Second, time.Minute, "failed"), "", "", ""),
		withCaches(startedAt(5, "acme/secret", at, time.Second, time.Minute, "succeeded"),
			alloc.ImageCacheWarm, alloc.ActionsCacheServed, alloc.BuildCacheWarm),
	}}
	a, _ := statsAPI(t, jobs)
	code, body := get(t, a, grantFor(t, "acme/api", "acme/web"), cachesPath, cachesPath+"?window=24h")
	c := cachesOf(t, code, body)

	var names []string
	byCache := map[api.CacheKind]api.CacheOutcomes{}
	for _, x := range c.Caches {
		names = append(names, string(x.Cache))
		byCache[x.Cache] = x
	}
	if want := []string{"image", "actions", "sticky", "git", "bazel", "go", "npm"}; c.Jobs != 4 ||
		strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("jobs %d, caches %v; want the 4 the caller may see and every cache once, in order", c.Jobs, names)
	}
	if img := byCache[api.CacheImage]; img.Observed != 3 || img.Warm != 2 || img.Cold != 1 ||
		len(img.Outcomes) != 2 || img.Outcomes[0] != (api.OutcomeCount{Outcome: "warm", Jobs: 2}) {
		t.Errorf("image = %+v; want 3 observed, 2 warm first, 1 cold, the unobserved job left out", img)
	}
	if act := byCache[api.CacheActions]; act.Observed != 3 || act.Warm != 0 || act.Cold != 0 ||
		act.Outcomes[0] != (api.OutcomeCount{Outcome: "served", Jobs: 2}) {
		t.Errorf("actions = %+v; want 2 served and 1 unavailable, neither warm nor cold", act)
	}
	if sticky := byCache[api.CacheSticky]; sticky.Observed != 2 || sticky.Warm != 1 || sticky.Cold != 1 {
		t.Errorf("sticky = %+v", sticky)
	}
	if npm := byCache[api.CacheNpm]; npm.Cache != api.CacheNpm || npm.Observed != 0 || len(npm.Outcomes) != 0 {
		t.Errorf("npm = %+v; want nothing observed", npm)
	}
	if git := byCache[api.CacheGit]; git.Observed != 1 || git.Warm != 1 {
		t.Errorf("git = %+v; want acme/web's one warm", git)
	}

	if len(c.Repositories) != 2 || c.Repositories[0].Repository != "acme/api" || c.Repositories[0].Jobs != 2 ||
		c.Repositories[1].Repository != "acme/web" || c.Repositories[1].Jobs != 2 {
		t.Fatalf("repositories = %+v; want acme/api and acme/web, two jobs each, and not acme/secret", c.Repositories)
	}
	api0 := c.Repositories[0].Caches
	if len(api0) != 2 || api0[0] != (api.RepositoryCache{Cache: api.CacheImage, Warm: 2}) ||
		api0[1] != (api.RepositoryCache{Cache: api.CacheSticky, Warm: 1, Cold: 1}) {
		t.Errorf("acme/api's caches = %+v; want image 2 warm, sticky 1 and 1, nothing for the Actions cache", api0)
	}
	if web := c.Repositories[1].Caches; len(web) != 2 || web[0] != (api.RepositoryCache{Cache: api.CacheImage, Cold: 1}) ||
		web[1] != (api.RepositoryCache{Cache: api.CacheGit, Warm: 1}) {
		t.Errorf("acme/web's caches = %+v; want image 1 cold, git 1 warm", web)
	}
}

// THE CACHES TAKE THE STATISTICS' WINDOW AND NOTHING THEY DO NOT.
func TestTheCachesRefuseWhatTheyDoNotTake(t *testing.T) {
	t.Parallel()

	a, _ := statsAPI(t, &fakeJobs{})
	for _, target := range []string{cachesPath + "?window=1y", cachesPath + "?compare=before"} {
		if code, body := get(t, a, grantFor(t, "acme/api"), cachesPath, target); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", target, code, body)
		}
	}
}
