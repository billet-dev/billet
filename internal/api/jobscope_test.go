package api_test

import (
	"bytes"
	"net/http"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
)

// A SHARED READ CUT BY EVERY REPOSITORY'S JOBS IS READ AGAIN AS THE CALLER'S OWN (#519): their
// figures are their jobs', from their scope, and they are told partial only when their own jobs
// passed the bound, never because another's did. A read that was whole is not read again.
func TestACutWindowIsReadAgainAsTheCallersOwn(t *testing.T) {
	t.Parallel()

	at := now.Add(-time.Hour)
	facts := []alloc.JobFact{
		withCaches(startedAt(1, "acme/api", at, time.Second, time.Minute, "succeeded"), alloc.ImageCacheWarm, "", ""),
		withCaches(startedAt(2, "globex/secret", at, time.Second, time.Minute, "succeeded"), alloc.ImageCacheWarm, "", ""),
	}

	// CUT, AND THE CALLER'S OWN JOBS WHOLE: not partial, only their own counted, and an older one
	// of theirs the cut dropped counted too.
	older := withCaches(startedAt(3, "acme/api", at.Add(-time.Hour), time.Second, time.Minute, "succeeded"),
		alloc.ImageCacheCold, "", "")
	cut := &fakeJobs{partial: true, facts: facts, scopedExtra: []alloc.JobFact{older}}
	a, _ := statsAPI(t, cut)
	for _, path := range []string{"/api/v1/jobs/stats", "/api/v1/jobs/trends", "/api/v1/jobs/energy", cachesPath} {
		code, body := get(t, a, grantFor(t, "acme/api"), path, path+"?window=24h")
		if code != http.StatusOK || containsPartial(t, body) {
			t.Errorf("%s: %d %s; want whole, the caller's own jobs having fit", path, code, body)
		}
	}
	if len(cut.readScopes) != 4 || len(cut.readScopes[0].RepositoryIDs) != 1 ||
		cut.readScopes[0].RepositoryIDs[0] != idsOf("acme/api").RepositoryID {
		t.Errorf("the scoped read was asked %+v; want the caller's scope by GitHub's id, once a route", cut.readScopes)
	}
	code, body := get(t, a, grantFor(t, "acme/api"), cachesPath, cachesPath+"?window=24h")
	c := cachesOf(t, code, body)
	if c.Jobs != 2 || len(c.Repositories) != 1 || c.Repositories[0].Repository != "acme/api" ||
		c.Caches[0].Warm != 1 || c.Caches[0].Cold != 1 {
		t.Errorf("caches = %+v; want acme/api's two jobs, the one the cut dropped among them", c)
	}

	// CUT, AND THE CALLER'S OWN JOBS PAST THE BOUND: partial.
	own := &fakeJobs{partial: true, scopedPartial: true, facts: facts}
	b, _ := statsAPI(t, own)
	code, body = get(t, b, grantFor(t, "acme/api"), cachesPath, cachesPath+"?window=24h")
	if c := cachesOf(t, code, body); !c.Partial {
		t.Errorf("the caller's own jobs past the bound answered whole")
	}

	// WHOLE: never read again.
	whole := &fakeJobs{facts: facts}
	w, _ := statsAPI(t, whole)
	code, body = get(t, w, grantFor(t, "acme/api"), cachesPath, cachesPath+"?window=24h")
	cachesOf(t, code, body)
	if len(whole.scopesAsked) != 0 {
		t.Errorf("a whole read was read again for %v", whole.scopesAsked)
	}

	// THE COUNTS THE SAME.
	counts := &fakeJobs{countsPartial: true, counts: []alloc.JobStateCount{
		group("acme/api", "small", "succeeded", false, true, 1),
		group("globex/secret", "small", "succeeded", false, true, 9),
	}}
	ca, _ := statsAPI(t, counts)
	got := countsAt(t, ca, grantFor(t, "acme/api"), countsPath)
	if got.Partial || got.Jobs != 1 {
		t.Errorf("counts = %+v; want acme/api's one job, whole", got)
	}
}

func containsPartial(t *testing.T, body []byte) bool {
	t.Helper()

	return bytes.Contains(body, []byte(`"partial":true`))
}
