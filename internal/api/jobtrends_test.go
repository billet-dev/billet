package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/webauth"
)

const trendsPath = "/api/v1/jobs/trends"

func trendsOf(t *testing.T, code int, body []byte) api.JobTrends {
	t.Helper()

	var tr api.JobTrends
	if err := json.Unmarshal(body, &tr); err != nil || code != http.StatusOK {
		t.Fatalf("%d %v %s", code, err, body)
	}

	return tr
}

// startedAt is fact n started at `at`, waiting wait before it and running run, with a result.
func startedAt(n int, repo string, at time.Time, wait, run time.Duration, result string) alloc.JobFact {
	f := fact(n, repo, "small", wait, run)
	f.StartedAt, f.GitHubQueuedAt = at, at.Add(-wait)
	if run > 0 {
		f.ResultAt = at.Add(run)
	}
	f.Result = result

	return f
}

// A DAY'S TRENDS ARE ITS HOURS, each job in the bucket it started in, counted by GitHub's
// result, with each bucket's wait and run at p50 and p90 and the whole day's beside them; a
// bucket no job recorded a figure in says none, never a zero.
func TestTrendsAreEachBucketsJobsAndTheirTimes(t *testing.T) {
	t.Parallel()

	since := now.Add(-24 * time.Hour)
	jobs := &fakeJobs{facts: []alloc.JobFact{
		startedAt(1, "acme/api", since.Add(10*time.Minute), 2*time.Second, time.Minute, "succeeded"),
		startedAt(2, "acme/api", since.Add(20*time.Minute), 4*time.Second, 3*time.Minute, "failed"),
		startedAt(3, "acme/api", since.Add(25*time.Hour/2), 10*time.Second, 2*time.Minute, "canceled"),
		startedAt(4, "acme/api", now.Add(-time.Minute), time.Second, 0, ""),
		startedAt(5, "acme/api", since.Add(-time.Minute), time.Hour, time.Hour, "succeeded"),
	}}
	a, _ := statsAPI(t, jobs)
	code, body := get(t, a, grantFor(t, "acme/api"), trendsPath, trendsPath+"?window=24h")
	tr := trendsOf(t, code, body)

	if tr.Window != "24h" || tr.BucketMillis != time.Hour.Milliseconds() || len(tr.Buckets) != 24 ||
		tr.Since != since.Format(time.RFC3339) || tr.Until != now.Format(time.RFC3339) {
		t.Fatalf("trends = %+v", tr)
	}
	first, middle, last := tr.Buckets[0], tr.Buckets[12], tr.Buckets[23]
	if first.Jobs != 2 || first.Succeeded != 1 || first.Failed != 1 || first.Start != since.Format(time.RFC3339) {
		t.Errorf("first hour = %+v", first)
	}
	if *first.WaitP50Millis != 2000 || *first.WaitP90Millis != 4000 || *first.RunP50Millis != 60_000 ||
		*first.RunP90Millis != 180_000 {
		t.Errorf("first hour's times = %d %d %d %d", *first.WaitP50Millis, *first.WaitP90Millis, *first.RunP50Millis,
			*first.RunP90Millis)
	}
	if middle.Jobs != 1 || middle.Cancelled != 1 {
		t.Errorf("the thirteenth hour = %+v; want the cancelled job, in either spelling", middle)
	}
	if last.Jobs != 1 || last.Other != 1 || last.RunP50Millis != nil || last.WaitP50Millis == nil {
		t.Errorf("last hour = %+v; want a job with no result yet, its wait and no run", last)
	}
	if empty := tr.Buckets[5]; empty.Jobs != 0 || empty.WaitP50Millis != nil || empty.RunP90Millis != nil {
		t.Errorf("an empty hour = %+v; want none of anything, null figures", empty)
	}
	// THE JOB THAT STARTED BEFORE THE WINDOW IS IN NO BUCKET, nor the whole day's.
	if tr.Total.Jobs != 4 || tr.Total.Succeeded != 1 || tr.Total.Failed != 1 || tr.Total.Cancelled != 1 ||
		tr.Total.Other != 1 || *tr.Total.RunP90Millis != 180_000 {
		t.Errorf("the day = %+v", tr.Total)
	}

	for window, buckets := range map[string]int{"7d": 28, "30d": 30} {
		code, body := get(t, a, grantFor(t, "acme/api"), trendsPath, trendsPath+"?window="+window)
		if tr := trendsOf(t, code, body); len(tr.Buckets) != buckets {
			t.Errorf("%s: %d buckets; want %d", window, len(tr.Buckets), buckets)
		}
	}
}

// NOTHING OF A REPOSITORY THE CALLER MAY NOT SEE REACHES A TREND, asked for by name or not, and
// the trends share the statistics' read of a window rather than read it again.
func TestTrendsAreOnlyWhatTheCallerMaySeeFromTheStatisticsRead(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{facts: []alloc.JobFact{
		startedAt(1, "acme/api", now.Add(-time.Hour), time.Second, time.Minute, "succeeded"),
		startedAt(2, "acme/secret", now.Add(-time.Hour), time.Hour, time.Hour, "failed"),
		startedAt(3, "", now.Add(-time.Hour), time.Hour, time.Hour, "failed"),
	}}
	a, _ := statsAPI(t, jobs)

	get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	for _, target := range []string{"", "?repository=acme/secret", "?tier=small"} {
		code, body := get(t, a, grantFor(t, "acme/api"), trendsPath, trendsPath+target)
		tr := trendsOf(t, code, body)
		want := 1
		if target == "?repository=acme/secret" {
			want = 0
		}
		if tr.Total.Jobs != want || tr.Total.Failed != 0 {
			t.Errorf("%q: the window = %+v; want %d of acme/api's and nothing of another's", target, tr.Total, want)
		}
		// EVERY STRETCH TOO, not only the window's whole.
		jobs, failed := 0, 0
		for _, b := range tr.Buckets {
			jobs, failed = jobs+b.Jobs, failed+b.Failed
		}
		if jobs != want || failed != 0 {
			t.Errorf("%q: the stretches hold %d jobs, %d failed; want %d and none", target, jobs, failed, want)
		}
	}
	if n := len(jobs.factReads()); n != 1 {
		t.Errorf("the statistics and the trends read the window %d times; want once", n)
	}
}

// A WINDOW'S STRETCHES RUN FROM ITS START, the first holding a job that started at it, and to its
// end, which holds none: a job that started at the very end is the next window's.
func TestTrendsAreOfTheWindowFromItsStartToBeforeItsEnd(t *testing.T) {
	t.Parallel()

	since := now.Add(-7 * 24 * time.Hour)
	jobs := &fakeJobs{facts: []alloc.JobFact{
		startedAt(1, "acme/api", since, time.Second, time.Minute, "succeeded"),
		startedAt(2, "acme/api", since.Add(6*time.Hour-time.Second), time.Second, time.Minute, "failed"),
		startedAt(3, "acme/api", since.Add(6*time.Hour), time.Second, time.Minute, "succeeded"),
		startedAt(4, "acme/api", now, time.Second, time.Minute, "failed"),
	}}
	a, _ := statsAPI(t, jobs)
	code, body := get(t, a, grantFor(t, "acme/api"), trendsPath, trendsPath+"?window=7d")
	tr := trendsOf(t, code, body)

	if len(tr.Buckets) != 28 || tr.BucketMillis != (6*time.Hour).Milliseconds() {
		t.Fatalf("%d stretches of %d ms; want 28 of six hours", len(tr.Buckets), tr.BucketMillis)
	}
	if b := tr.Buckets[0]; b.Jobs != 2 || b.Succeeded != 1 || b.Failed != 1 {
		t.Errorf("the first stretch = %+v; want the job at the window's start and the one just before six hours", b)
	}
	if b := tr.Buckets[1]; b.Jobs != 1 || b.Succeeded != 1 || b.Start != since.Add(6*time.Hour).Format(time.RFC3339) {
		t.Errorf("the second stretch = %+v; want the job at six hours", b)
	}
	if tr.Total.Jobs != 3 || tr.Buckets[27].Jobs != 0 {
		t.Errorf("the window holds %d jobs and its last stretch %d; want the one at its end in neither", tr.Total.Jobs,
			tr.Buckets[27].Jobs)
	}
}

// THE TRENDS COUNT IN THE STATISTICS' OWN PLACES: with all four taken, a request waits, one that
// gives up is answered nothing, and the one that waited is answered once a place frees.
func TestTrendsCountInTheStatisticsPlaces(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		jobs := &fakeJobs{facts: []alloc.JobFact{fact(1, "acme/api", "small", 0, time.Minute)}}
		a, err := api.New(jobs, nil, nil, nil, time.Now)
		if err != nil {
			t.Fatalf("api.New: %v", err)
		}
		release := api.HoldStatsComputing(a)

		serve := func(ctx context.Context) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(webauth.WithGrant(ctx, grantFor(t, "acme/api")),
				http.MethodGet, trendsPath, http.NoBody)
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

// A REQUEST THE TRENDS DO NOT UNDERSTAND IS REFUSED BEFORE ANYTHING IS READ, and one person asks
// at most thirty times a minute, apart from the statistics.
func TestTrendsRefuseWhatTheyCannotAnswer(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{}
	a, _ := statsAPI(t, jobs)
	for _, target := range []string{"?window=1y", "?bucket=1h", "?repository=acme", "?split=repository",
		"?split=tier&split=workflow", "?split=%ZZ", "?split=tier&split=%ZZ"} {
		code, body := get(t, a, grantFor(t, "acme/api"), trendsPath, trendsPath+target)
		if code != http.StatusBadRequest || codeOf(t, body) != api.CodeBadRequest {
			t.Errorf("%s: %d %s; want 400", target, code, body)
		}
	}
	if n := len(jobs.factReads()); n != 0 {
		t.Errorf("refused requests read the ledger %d times", n)
	}
	for i := range 30 {
		if code, body := get(t, a, grantFor(t, "acme/api"), trendsPath, trendsPath); code != http.StatusOK {
			t.Fatalf("request %d: %d %s", i+1, code, body)
		}
	}
	if code, body := get(t, a, grantFor(t, "acme/api"), trendsPath, trendsPath); code != http.StatusTooManyRequests ||
		codeOf(t, body) != api.CodeTooManyRequests {
		t.Errorf("the thirty-first: %d %s; want 429", code, body)
	}
	if code, body := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats"); code != http.StatusOK {
		t.Errorf("statistics after the trends' limit: %d %s; want answered", code, body)
	}
}

// A SPLIT IS THE BUSIEST EIGHT GROUPS AND THE REST (#519): split by tier, ten tiers answer the eight
// busiest, busiest first and a tie by name (so the eighth is c, not d, though both ran 3), each over the
// same buckets as the whole, and the last two as one series of the rest; every job is in exactly one
// series, so the series add up to the whole, bucket by bucket. Without a split there is none.
func TestASplitIsTheBusiestEightGroupsAndTheRest(t *testing.T) {
	t.Parallel()

	since := now.Add(-24 * time.Hour)
	tiers := []struct {
		name string
		jobs int
	}{{"a", 1}, {"c", 3}, {"d", 3}, {"e", 4}, {"f", 5}, {"g", 6}, {"h", 7}, {"i", 8}, {"j", 9}, {"k", 10}}
	var facts []alloc.JobFact
	n := 0
	for _, tier := range tiers {
		for j := range tier.jobs {
			n++
			f := startedAt(n, "acme/api", since.Add(time.Duration(j)*time.Hour+time.Minute), time.Second, time.Minute,
				map[bool]string{true: "failed", false: "succeeded"}[j%3 == 0])
			f.Tier = tier.name
			facts = append(facts, f)
		}
	}
	a, _ := statsAPI(t, &fakeJobs{facts: facts})
	g := grantFor(t, "acme/api")

	tr := askTrends(t, a, g, trendsPath+"?window=24h&split=tier")
	if tr.Split != "tier" || len(tr.Series) != 9 {
		t.Fatalf("split by tier = %q with %d series; want tier and 9", tr.Split, len(tr.Series))
	}
	want := []struct {
		name string
		jobs int
	}{{"k", 10}, {"j", 9}, {"i", 8}, {"h", 7}, {"g", 6}, {"f", 5}, {"e", 4}, {"c", 3}}
	for i, w := range want {
		if s := tr.Series[i]; s.Group != w.name || s.Rest || s.Total.Jobs != w.jobs {
			t.Errorf("series %d = %q rest %t with %d jobs; want %s with %d", i, s.Group, s.Rest, s.Total.Jobs, w.name, w.jobs)
		}
	}
	if rest := tr.Series[8]; !rest.Rest || rest.Group != "" || rest.Total.Jobs != 4 {
		t.Errorf("the rest = %+v; want d's 3 jobs and a's 1 as the rest", rest.Total)
	}
	for b := range tr.Buckets {
		jobs, failed := 0, 0
		for _, s := range tr.Series {
			if len(s.Buckets) != len(tr.Buckets) || s.Buckets[b].Start != tr.Buckets[b].Start {
				t.Fatalf("series %q has buckets unlike the whole's", s.Group)
			}
			jobs, failed = jobs+s.Buckets[b].Jobs, failed+s.Buckets[b].Failed
		}
		if jobs != tr.Buckets[b].Jobs || failed != tr.Buckets[b].Failed {
			t.Errorf("bucket %d: the series hold %d jobs, %d failed; the whole %d, %d", b, jobs, failed,
				tr.Buckets[b].Jobs, tr.Buckets[b].Failed)
		}
	}

	// BY WORKFLOW, a workflow by its repository and path.
	byWorkflow := askTrends(t, a, g, trendsPath+"?window=24h&split=workflow")
	if len(byWorkflow.Series) != 1 || byWorkflow.Series[0].Group != "acme/api/.github/workflows/ci.yml" ||
		byWorkflow.Series[0].Total.Jobs != n {
		t.Errorf("split by workflow = %+v; want one series of all %d jobs", byWorkflow.Series, n)
	}

	none := askTrends(t, a, g, trendsPath+"?window=24h")
	if none.Split != "" || none.Series == nil || len(none.Series) != 0 {
		t.Errorf("no split = %q, %v; want none and an empty list", none.Split, none.Series)
	}
}

// A SPLIT IS OF WHAT THE CALLER MAY SEE (#519): another repository's tier is no group.
func TestASplitIsOfWhatTheCallerMaySee(t *testing.T) {
	t.Parallel()

	since := now.Add(-24 * time.Hour)
	mine := startedAt(1, "acme/api", since.Add(time.Hour), time.Second, time.Minute, "succeeded")
	theirs := startedAt(2, "acme/secret", since.Add(time.Hour), time.Second, time.Minute, "succeeded")
	theirs.Tier = "secret-tier"
	a, _ := statsAPI(t, &fakeJobs{facts: []alloc.JobFact{mine, theirs}})

	tr := askTrends(t, a, grantFor(t, "acme/api"), trendsPath+"?window=24h&split=tier")
	if len(tr.Series) != 1 || tr.Series[0].Group != "small" {
		t.Errorf("series = %+v; want acme/api's tier alone", tr.Series)
	}
}

// askTrends is the trends a asks of g for target.
func askTrends(t *testing.T, a *api.API, g *webauth.Grant, target string) api.JobTrends {
	t.Helper()

	code, body := get(t, a, g, trendsPath, target)

	return trendsOf(t, code, body)
}
