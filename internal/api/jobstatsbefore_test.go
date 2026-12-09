package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
)

const comparePath = "/api/v1/jobs/stats?window=7d&compare=before"

// A TIER'S HISTOGRAMS COUNT ITS WAITS AND RUNS BY THE ANSWER'S EDGES, each from the samples
// its percentiles are over: a value on an edge is counted after it, a wait below zero in the
// first bucket and a run past the last edge in the last, so each sums to its count.
func TestStatisticsHistogramsCountEachMeasureByTheEdges(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{facts: []alloc.JobFact{
		fact(1, "acme/api", "small", -2*time.Second, 4*time.Second),
		fact(2, "acme/api", "small", 5*time.Second, 5*time.Second),
		fact(3, "acme/api", "small", 20*time.Second, 2*time.Hour),
		fact(4, "acme/api", "small", time.Hour, time.Hour),
		fact(5, "acme/api", "small", 30*time.Second, 0),
	}}
	a, _ := statsAPI(t, jobs)
	s := statsOf(t, http.StatusOK, mustGet(t, a, "acme/api", "/api/v1/jobs/stats"))

	wantEdges := []int64{5000, 15000, 30000, 60000, 120000, 300000, 600000, 1800000, 3600000}
	if !slices.Equal(s.HistogramEdgesMillis, wantEdges) {
		t.Fatalf("edges = %v; want %v", s.HistogramEdgesMillis, wantEdges)
	}
	if len(s.Tiers) != 1 {
		t.Fatalf("tiers = %+v; want small alone", s.Tiers)
	}
	tier := s.Tiers[0]
	//                        <5s 5-15s 15-30 30-1m 1-2m 2-5m 5-10 10-30 30-60 >=1h
	wantWait := []int{1, 1, 1, 1, 0, 0, 0, 0, 0, 1}
	wantRun := []int{1, 1, 0, 0, 0, 0, 0, 0, 0, 2}
	if !slices.Equal(tier.WaitHistogram, wantWait) || !slices.Equal(tier.RunHistogram, wantRun) {
		t.Errorf("wait %v, run %v; want %v and %v", tier.WaitHistogram, tier.RunHistogram, wantWait, wantRun)
	}
	if sum(tier.WaitHistogram) != tier.Wait.Count || sum(tier.RunHistogram) != tier.Run.Count {
		t.Errorf("the histograms sum to %d and %d; want their counts, %d and %d", sum(tier.WaitHistogram),
			sum(tier.RunHistogram), tier.Wait.Count, tier.Run.Count)
	}
}

// A REQUEST THAT DOES NOT COMPARE reads nothing of the window before and says none.
func TestStatisticsThatDoNotCompareReadNothingBefore(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{facts: []alloc.JobFact{fact(1, "acme/api", "small", time.Second, time.Minute)}}
	a, _ := statsAPI(t, jobs)
	s := statsOf(t, http.StatusOK, mustGet(t, a, "acme/api", "/api/v1/jobs/stats"))

	if s.Before != nil || len(jobs.factReads()) != 1 || jobs.earliestCount() != 0 {
		t.Errorf("before = %+v after %d reads and %d of the earliest start; want none of either",
			s.Before, len(jobs.factReads()), jobs.earliestCount())
	}
}

// THE WINDOW BEFORE IS THE SPAN BEFORE THIS ONE, its figures over the same jobs the caller may
// see and asked for: another repository's jobs reach none of its tiers.
func TestTheWindowBeforeIsTheSpanBeforeAndOnlyWhatTheCallerMaySee(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{earliest: now.Add(-30 * 24 * time.Hour), facts: []alloc.JobFact{
		fact(1, "acme/api", "small", time.Second, time.Minute),
		fact(2, "acme/api", "small", 2*time.Second, 2*time.Minute),
		fact(3, "acme/secret", "small", time.Hour, 5*time.Hour),
		fact(4, "acme/secret", "large", time.Hour, 5*time.Hour),
	}}
	a, _ := statsAPI(t, jobs)
	s := statsOf(t, http.StatusOK, mustGet(t, a, "acme/api", comparePath))

	b := s.Before
	if b == nil || b.State != api.BeforeCompared {
		t.Fatalf("before = %+v; want compared", b)
	}
	week := 7 * 24 * time.Hour
	if b.Since != now.Add(-2*week).Format(time.RFC3339) || b.Until != now.Add(-week).Format(time.RFC3339) {
		t.Errorf("before is %s to %s; want the week before this one", b.Since, b.Until)
	}
	reads := jobs.factReads()
	if !slices.ContainsFunc(reads, func(w [2]time.Time) bool {
		return w[0].Equal(now.Add(-2*week)) && w[1].Equal(now.Add(-week))
	}) {
		t.Errorf("the reads were %v; want one of the week before", reads)
	}
	if len(b.Tiers) != 1 || b.Tiers[0].Tier != "small" || b.Tiers[0].Jobs != 2 || b.Tiers[0].Run.Count != 2 ||
		sum(b.Tiers[0].RunHistogram) != 2 || *b.Tiers[0].Run.P90Millis != (2*time.Minute).Milliseconds() {
		t.Errorf("before's tiers = %+v; want small with acme/api's two jobs alone", b.Tiers)
	}

	// NARROWED AS ASKED, the window before is narrowed alike.
	s = statsOf(t, http.StatusOK, mustGet(t, a, "acme/api", comparePath+"&tier=large"))
	if s.Before == nil || len(s.Before.Tiers) != 0 {
		t.Errorf("before narrowed to large = %+v; want no tier", s.Before)
	}
}

// THE WINDOWS COMPARE ONLY WHERE THEY CAN: a partial window, a ledger that records nothing
// before the window before, and a read that failed are each said, and give no figures.
func TestTheWindowBeforeSaysWhyItDoesNotCompare(t *testing.T) {
	t.Parallel()

	week := 7 * 24 * time.Hour
	for _, c := range []struct {
		name string
		jobs *fakeJobs
		want string
	}{
		{"partial", &fakeJobs{partial: true, earliest: now.Add(-3 * week)}, api.BeforePartial},
		{"no job recorded", &fakeJobs{}, api.BeforeUnrecorded},
		{"recorded only since inside it", &fakeJobs{earliest: now.Add(-2*week + time.Second)}, api.BeforeUnrecorded},
		{"recorded from its start", &fakeJobs{earliest: now.Add(-2 * week)}, api.BeforeCompared},
		{"unreadable", &fakeJobs{earliestErr: errors.New("the ledger is gone")}, api.BeforeUnreadable},
	} {
		c.jobs.facts = []alloc.JobFact{fact(1, "acme/api", "small", time.Second, time.Minute)}
		a, _ := statsAPI(t, c.jobs)
		s := statsOf(t, http.StatusOK, mustGet(t, a, "acme/api", comparePath))
		if s.Before == nil || s.Before.State != c.want {
			t.Errorf("%s: before = %+v; want %s", c.name, s.Before, c.want)

			continue
		}
		if c.want != api.BeforeCompared && len(s.Before.Tiers) != 0 {
			t.Errorf("%s: before gives tiers %+v; want none where it does not compare", c.name, s.Before.Tiers)
		}
		// THIS WINDOW IS ANSWERED WHATEVER BECAME OF THE ONE BEFORE.
		if len(s.Tiers) != 1 {
			t.Errorf("%s: tiers = %+v; want this window's", c.name, s.Tiers)
		}
	}
}

// A WINDOW BEFORE NOT READ IN TIME is said so, and this window is answered without it; the
// read goes on, and the next request has it.
func TestTheWindowBeforeNotReadInTimeIsSaidAndReadOn(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		// THE BUBBLE'S CLOCK BEGINS IN 2000, so the ledger records jobs from before it.
		jobs := &fakeJobs{earliest: time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC), earliestGate: gate,
			facts: []alloc.JobFact{fact(1, "acme/api", "small", time.Second, time.Minute)}}
		a, err := api.New(jobs, nil, nil, nil, time.Now)
		if err != nil {
			t.Fatalf("api.New: %v", err)
		}

		start := time.Now()
		s := statsOf(t, http.StatusOK, mustGet(t, a, "acme/api", comparePath))
		if s.Before == nil || s.Before.State != api.BeforeNotInTime || len(s.Tiers) != 1 {
			t.Fatalf("before = %+v, tiers %+v; want not in time, and this window answered", s.Before, s.Tiers)
		}
		if waited := time.Since(start); waited != 5*time.Second {
			t.Errorf("waited %s for the window before; want 5s", waited)
		}

		close(gate)
		synctest.Wait()
		s = statsOf(t, http.StatusOK, mustGet(t, a, "acme/api", comparePath))
		if s.Before == nil || s.Before.State != api.BeforeCompared || jobs.earliestCount() != 1 {
			t.Errorf("then before = %+v after %d reads of the earliest; want the one read on, compared", s.Before,
				jobs.earliestCount())
		}
	})
}

// A CALLER THAT GOES while it waits for the window before is answered nothing.
func TestACallerGoneWhileTheWindowBeforeIsReadIsAnsweredNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		defer close(gate)
		jobs := &fakeJobs{earliestGate: gate, facts: []alloc.JobFact{fact(1, "acme/api", "small", time.Second, time.Minute)}}
		a, err := api.New(jobs, nil, nil, nil, time.Now)
		if err != nil {
			t.Fatalf("api.New: %v", err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		rec := httptest.NewRecorder()
		var wg sync.WaitGroup
		wg.Go(func() {
			req := httptest.NewRequestWithContext(webauth.WithGrant(ctx, grantFor(t, "acme/api")), http.MethodGet,
				comparePath, http.NoBody)
			a.ServeHTTP(rec, req)
		})
		synctest.Wait()
		cancel()
		wg.Wait()
		if rec.Body.Len() != 0 {
			t.Errorf("the caller that left was answered %d %s; want nothing", rec.Code, rec.Body)
		}
	})
}

// COMPARE TAKES ONE WORD.
func TestStatisticsRefuseACompareTheyDoNotTake(t *testing.T) {
	t.Parallel()

	a, _ := statsAPI(t, &fakeJobs{})
	code, body := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats?compare=after")
	if code != http.StatusBadRequest {
		t.Errorf("compare=after answered %d %s; want 400", code, body)
	}
}

func mustGet(t *testing.T, a *api.API, repo, target string) []byte {
	t.Helper()

	code, body := get(t, a, grantFor(t, repo), "/api/v1/jobs/stats", target)
	if code != http.StatusOK {
		t.Fatalf("%s answered %d %s", target, code, body)
	}

	return body
}

func sum(xs []int) int {
	n := 0
	for _, x := range xs {
		n += x
	}

	return n
}
