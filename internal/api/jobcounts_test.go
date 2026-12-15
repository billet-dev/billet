package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/webauth"
)

const countsPath = "/api/v1/jobs/counts"

// group is n jobs of repo on tier with one result and whether a lease's end and a start are
// recorded.
func group(repo, tier, result string, concluded, started bool, n int64) alloc.JobStateCount {
	return alloc.JobStateCount{Repo: repo, Tier: tier, Result: result, Concluded: concluded, Started: started, Jobs: n}
}

func countsOf(t *testing.T, code int, body []byte) api.JobCounts {
	t.Helper()

	var c api.JobCounts
	if err := json.Unmarshal(body, &c); err != nil || code != http.StatusOK {
		t.Fatalf("%d %v %s", code, err, body)
	}

	return c
}

// countsAt is the counts the grant is answered for target.
func countsAt(t *testing.T, a *api.API, g *webauth.Grant, target string) api.JobCounts {
	t.Helper()

	code, body := get(t, a, g, countsPath, target)

	return countsOf(t, code, body)
}

// statesOf is a count's states as "state/result=n", most first.
func statesOf(c api.JobCounts) string {
	parts := make([]string, 0, len(c.States))
	for _, s := range c.States {
		parts = append(parts, string(s.State)+"/"+s.Result+"="+strconv.FormatInt(s.Jobs, 10))
	}

	return strings.Join(parts, " ")
}

// A JOB IS COUNTED IN THE STATE THE LIST SAYS IT IS IN, by the one rule: a result is
// finished whatever else is recorded, a lease's end with no result is ended, a start with
// neither is running, and nothing is waiting; a result is named only for a finished job.
func TestCountsAreTheListsStates(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{counts: []alloc.JobStateCount{
		group("acme/api", "small", "succeeded", false, true, 5),
		group("acme/api", "small", "succeeded", true, true, 2),
		group("acme/api", "large", "failed", false, true, 3),
		group("acme/api", "small", "", true, true, 1),
		group("acme/api", "small", "", true, false, 1),
		group("acme/api", "small", "", false, true, 4),
		group("acme/api", "small", "", false, false, 6),
	}}
	a, _ := statsAPI(t, jobs)
	c := countsAt(t, a, grantFor(t, "acme/api"), countsPath)

	want := "finished/succeeded=7 waiting/=6 running/=4 finished/failed=3 ended/=2"
	if got := statesOf(c); got != want || c.Jobs != 22 {
		t.Errorf("states %q, %d jobs; want %q, 22", got, c.Jobs, want)
	}
	if c.Window != "7d" || c.Partial {
		t.Errorf("window %q partial %v; want 7d, whole", c.Window, c.Partial)
	}
}

// NOTHING OF A REPOSITORY THE CALLER MAY NOT SEE IS COUNTED, nor a job whose repository was
// not recorded, even asked for by name; the caller's narrowing is the repository without
// case and the tier exactly.
func TestCountsAreOnlyWhatTheCallerMaySee(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{counts: []alloc.JobStateCount{
		group("acme/api", "small", "failed", false, true, 1),
		group("ACME/Api", "large", "failed", false, true, 2),
		group("acme/secret", "small", "failed", false, true, 40),
		group("", "small", "failed", false, true, 50),
	}}
	a, _ := statsAPI(t, jobs)

	for target, want := range map[string]string{
		"":                                   "finished/failed=3",
		"?repository=acme/api":               "finished/failed=3",
		"?repository=Acme/API&tier=large":    "finished/failed=2",
		"?tier=small":                        "finished/failed=1",
		"?repository=acme/secret":            "",
		"?repository=acme/secret&tier=small": "",
	} {
		c := countsAt(t, a, grantFor(t, "acme/api"), countsPath+target)
		var sum int64
		for _, s := range c.States {
			sum += s.Jobs
		}
		if got := statesOf(c); got != want || sum != c.Jobs {
			t.Errorf("%q counted %s (%d in all); want %q, its states summing to the whole", target, got, c.Jobs,
				want)
		}
	}
}

// ONE READ OF A WINDOW SERVES EVERY CALLER FOR A MINUTE, each answered only their own, and a
// partial read says so.
func TestCountsAreOneReadOfAWindowAMinute(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{countsPartial: true, scopedCountsPartial: true, counts: []alloc.JobStateCount{
		group("acme/api", "small", "succeeded", false, true, 1),
		group("acme/web", "small", "succeeded", false, true, 2),
	}}
	a, advance := statsAPI(t, jobs)

	apiCounts := countsAt(t, a, grantFor(t, "acme/api"), countsPath)
	webCounts := countsAt(t, a, grantFor(t, "acme/web"), countsPath+"?window=7d")
	if n := len(jobs.countReads()); n != 1 {
		t.Fatalf("two callers of one window read it %d times; want once", n)
	}
	if apiCounts.Jobs != 1 || webCounts.Jobs != 2 || !apiCounts.Partial {
		t.Errorf("counts %d and %d, partial %v; want each caller's own, partial said", apiCounts.Jobs,
			webCounts.Jobs, apiCounts.Partial)
	}
	if w := jobs.countReads()[0]; !w[1].Equal(now) || !w[0].Equal(now.Add(-7*24*time.Hour)) {
		t.Errorf("the default window read %v; want the seven days to now", w)
	}
	if apiCounts.Since != now.Add(-7*24*time.Hour).Format(time.RFC3339) || apiCounts.Until != now.Format(time.RFC3339) {
		t.Errorf("since %s until %s; want the read's own ends", apiCounts.Since, apiCounts.Until)
	}

	get(t, a, grantFor(t, "acme/api"), countsPath, countsPath+"?window=30d")
	if reads := jobs.countReads(); len(reads) != 2 || !reads[1][0].Equal(now.Add(-30*24*time.Hour)) {
		t.Errorf("another window's reads = %v; want a read of its own", reads)
	}

	// THE LAST HOUR AND SIX, the newest jobs' windows (#519), each a read of its own, and neither the
	// statistics' window.
	for i, w := range []struct {
		name string
		span time.Duration
	}{{"1h", time.Hour}, {"6h", 6 * time.Hour}} {
		c := countsAt(t, a, grantFor(t, "acme/api"), countsPath+"?window="+w.name)
		if reads := jobs.countReads(); len(reads) != 3+i || !reads[2+i][0].Equal(now.Add(-w.span)) || c.Window != w.name {
			t.Errorf("window %s read %v and answered %q; want a read of its own over its span", w.name, reads, c.Window)
		}
	}
	if code, _ := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats?window=1h"); code != http.StatusBadRequest {
		t.Errorf("the statistics took the counts' 1h window: %d", code)
	}

	// THE STATISTICS' READ IS NOT THE COUNTS', nor the other way round.
	get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	if len(jobs.countReads()) != 4 || len(jobs.factReads()) != 1 {
		t.Errorf("counts read %d times and facts %d; want each its own read", len(jobs.countReads()),
			len(jobs.factReads()))
	}

	advance(time.Minute)
	get(t, a, grantFor(t, "acme/api"), countsPath, countsPath)
	if n := len(jobs.countReads()); n != 5 {
		t.Errorf("a window a minute old was not read again: %d reads", n)
	}
}

// A COUNT THAT COULD NOT BE READ, OR PANICKED, IS COULD-NOT-TELL, quoting nothing of why,
// and the next request asks again.
func TestCountsThatCouldNotBeReadAreAskedAgain(t *testing.T) {
	t.Parallel()

	for name, jobs := range map[string]*fakeJobs{
		"failed":   {countsErr: errors.New("disk on fire")},
		"panicked": {countsPanics: true},
	} {
		a, _ := statsAPI(t, jobs)
		code, body := get(t, a, grantFor(t, "acme/api"), countsPath, countsPath)
		if code != http.StatusServiceUnavailable || codeOf(t, body) != api.CodeUnavailable ||
			!strings.Contains(string(body), "the counts could not be read") ||
			strings.Contains(string(body), "disk") || strings.Contains(string(body), "panic") {
			t.Fatalf("%s: %d %s; want 503 could-not-tell, quoting nothing", name, code, body)
		}

		jobs.mu.Lock()
		jobs.countsErr, jobs.countsPanics = nil, false
		jobs.mu.Unlock()
		code, _ = get(t, a, grantFor(t, "acme/api"), countsPath, countsPath)
		if code != http.StatusOK || len(jobs.countReads()) != 2 {
			t.Errorf("%s: %d after %d reads; want a fresh read answered", name, code, len(jobs.countReads()))
		}
	}
}

// A REQUEST THE COUNTS DO NOT UNDERSTAND IS REFUSED BEFORE ANYTHING IS READ, and one person
// asks at most thirty times a minute.
func TestCountsRefuseWhatTheyCannotAnswer(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{}
	a, _ := statsAPI(t, jobs)
	for _, target := range []string{"?window=1y", "?window=", "?window=%ZZ", "?repository=acme%2Fapi&tier=%", "?workflow=acme/api/.github/workflows/ci.yml",
		"?repository=acme", "?tier=a&tier=b"} {
		code, body := get(t, a, grantFor(t, "acme/api"), countsPath, countsPath+target)
		if code != http.StatusBadRequest || codeOf(t, body) != api.CodeBadRequest {
			t.Errorf("%s: %d %s; want 400", target, code, body)
		}
	}
	if n := len(jobs.countReads()); n != 0 {
		t.Errorf("refused requests read the ledger %d times", n)
	}

	for i := range 30 {
		if code, body := get(t, a, grantFor(t, "acme/api"), countsPath, countsPath); code != http.StatusOK {
			t.Fatalf("request %d: %d %s; want thirty answered", i+1, code, body)
		}
	}
	code, body := get(t, a, grantFor(t, "acme/api"), countsPath, countsPath)
	if code != http.StatusTooManyRequests || codeOf(t, body) != api.CodeTooManyRequests {
		t.Errorf("the thirty-first: %d %s; want 429", code, body)
	}

	// THE COUNTS' LIMIT IS THEIR OWN: the statistics still answer the same person.
	if code, body := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats"); code != http.StatusOK {
		t.Errorf("statistics after the counts' limit: %d %s; want answered", code, body)
	}
}

// FOUR REQUESTS COUNT FROM A READ AT ONCE: with every place taken, a fifth waits, one that gives
// up while it waits is answered nothing, and the one that waited is answered once a place frees.
func TestCountsCountAFewAtOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		jobs := &fakeJobs{counts: []alloc.JobStateCount{group("acme/api", "small", "failed", false, true, 1)}}
		a, err := api.New(jobs, nil, nil, nil, time.Now)
		if err != nil {
			t.Fatalf("api.New: %v", err)
		}
		release := api.HoldCountsComputing(a)

		serve := func(ctx context.Context) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(webauth.WithGrant(ctx, grantFor(t, "acme/api")),
				http.MethodGet, countsPath, http.NoBody)
			a.ServeHTTP(rec, req)

			return rec
		}

		gone, cancel := context.WithCancel(t.Context())
		var waited, abandoned *httptest.ResponseRecorder
		var wg sync.WaitGroup
		wg.Go(func() { waited = serve(t.Context()) })
		wg.Go(func() { abandoned = serve(gone) })
		synctest.Wait()

		cancel()
		synctest.Wait()
		if abandoned == nil || abandoned.Body.Len() != 0 {
			t.Fatalf("the caller that gave up while it waited was answered %v; want nothing", abandoned)
		}
		if waited != nil {
			t.Fatalf("a request counted with every place taken: %d", waited.Code)
		}

		release()
		wg.Wait()
		if waited.Code != http.StatusOK {
			t.Errorf("the request that waited was answered %d; want 200", waited.Code)
		}
	})
}
