package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/webauth"
)

// trendBuckets is how long each of a window's buckets is: an hour of a day, six hours of a
// week, and a day of thirty.
var trendBuckets = map[string]time.Duration{"24h": time.Hour, "7d": 6 * time.Hour, "30d": 24 * time.Hour}

// trendsPerMinute is how often one person asks for trends a minute, apart from the statistics.
const trendsPerMinute = 30

// trendSeries is how many of a split's busiest groups are a series each; the rest are one more.
const trendSeries = 8

// trendsParameters is the statistics' window, repository and tier, their compare (taken and answered
// nothing, as the trends always took it), and split.
var trendsParameters = append(slices.Clone(statsParameters[:3]),
	Parameter{Name: "compare", Description: "before, and nothing else, taken for the statistics' sake and changing " +
		"nothing: the trends compare no window"},
	Parameter{Name: "split", Description: "tier or workflow, nothing else: the busiest eight groups of the jobs by " +
		"it, each a series of the same buckets, and the rest of the jobs as one more"})

// JobTrends is how the jobs the caller may see that started in a window went over it, bucket by
// bucket: each bucket's jobs by GitHub's result, and how long they waited and ran at p50 and p90,
// counted from the statistics' own read of the window, so the two say the same of it.
type JobTrends struct {
	// Window is the window asked for, and Since and Until its ends, RFC 3339 in UTC, the
	// moment the read was made, shared with the statistics for a minute.
	Window string `json:"window"`
	Since  string `json:"since"`
	Until  string `json:"until"`
	// BucketMillis is each bucket's length; the first starts at Since.
	BucketMillis int64 `json:"bucket_ms"`
	// Partial says the jobs you may see in the window are more than one read takes, so their oldest are left out.
	Partial bool `json:"partial"`
	// Total is the whole window, as one bucket starting at Since.
	Total   TrendBucket   `json:"total"`
	Buckets []TrendBucket `json:"buckets"`
	// Split is what the jobs are split by, tier or workflow, empty where no split was asked; Series
	// is the split's busiest groups by jobs, at most eight, each over the same buckets as Buckets,
	// busiest first, then the rest of the jobs as one series with Rest set, where there are more
	// groups. Empty where no split was asked; every job of Total is in exactly one series.
	Split  string        `json:"split"`
	Series []TrendSeries `json:"series" nullable:"false"`
}

// TrendSeries is one group of a split: its name (a tier, or a workflow as owner/name/path), or the
// rest of the jobs, and its jobs over the window and bucket by bucket.
type TrendSeries struct {
	Group   string        `json:"group"`
	Rest    bool          `json:"rest"`
	Total   TrendBucket   `json:"total"`
	Buckets []TrendBucket `json:"buckets"`
}

// TrendBucket is the jobs that started in one stretch of a window. Succeeded, Failed and
// Cancelled are GitHub's results; Other is a job with any other result, or none yet. A
// percentile is null where no job of the bucket recorded that figure, never a zero.
type TrendBucket struct {
	Start         string `json:"start"`
	Jobs          int    `json:"jobs"`
	Succeeded     int    `json:"succeeded"`
	Failed        int    `json:"failed"`
	Cancelled     int    `json:"cancelled"`
	Other         int    `json:"other"`
	WaitP50Millis *int64 `json:"wait_p50_ms"`
	WaitP90Millis *int64 `json:"wait_p90_ms"`
	RunP50Millis  *int64 `json:"run_p50_ms"`
	RunP90Millis  *int64 `json:"run_p90_ms"`
}

var refuseTrendsTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
	"too many requests for trends just now; try again in a minute"}

// jobTrends answers the trends of the jobs the grant sees, from the statistics' shared read.
func (a *API) jobTrends(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	// A QUERY THAT DOES NOT DECODE IS REFUSED, never read as the pairs that did.
	if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "the query is not one")

		return
	}
	q, err := readStatsQueryOf(r, trendsParameters,
		"a parameter the trends do not take is given; they take window, repository, tier, compare and split")
	if err == nil {
		err = q.readSplit(r)
	}
	if err != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, err.Error())

		return
	}
	if !a.trendsAsks.take(personKey(g)) {
		a.writeRefusal(w, refuseTrendsTooMany)

		return
	}

	// THE STATISTICS' OWN READ, the same window read once for both and every caller.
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

	out := func() JobTrends {
		// GIVEN BACK ON EVERY PATH: four places lost to panics would hold the statistics and the
		// trends alike.
		defer func() { <-a.stats.computing }()

		return trendsOf(q.window, trendBuckets[q.window], q.split, read, a.seenFacts(g, q, read))
	}()

	WriteJSON(w, http.StatusOK, out)
}

// readSplit reads a trends request's split: none, tier or workflow.
func (q *statsQuery) readSplit(r *http.Request) error {
	s, ok := given(r.URL.Query(), "split")
	switch {
	case !ok:
		return nil
	case s != "tier" && s != "workflow":
		return errors.New("split must be tier or workflow")
	}
	q.split = s

	return nil
}

// trendsOf is the trends of the jobs seen, from a read, in buckets of bucket from its start, and split
// by split where it names one.
func trendsOf(window string, bucket time.Duration, split string, read statsRead, seen []*alloc.JobFact) JobTrends {
	out := JobTrends{Window: window, Since: read.since.Format(time.RFC3339), Until: read.until.Format(time.RFC3339),
		BucketMillis: bucket.Milliseconds(), Partial: read.partial, Split: split, Series: []TrendSeries{}}

	// A JOB OUTSIDE THE WINDOW'S ENDS is in no bucket and no series, whatever the read gave.
	var in []*alloc.JobFact
	for _, f := range seen {
		if !f.StartedAt.Before(read.since) && f.StartedAt.Before(read.until) {
			in = append(in, f)
		}
	}
	out.Total, out.Buckets = bucketsOf(read, bucket, in)
	if split == "" {
		return out
	}

	byGroup := map[string][]*alloc.JobFact{}
	for _, f := range in {
		key := f.Tier
		if split == "workflow" {
			key = f.Workflow()
		}
		byGroup[key] = append(byGroup[key], f)
	}
	groups := make([]string, 0, len(byGroup))
	for k := range byGroup {
		groups = append(groups, k)
	}
	// BUSIEST FIRST, then by name, so the same window answers the same order.
	slices.SortFunc(groups, func(a, b string) int {
		if d := len(byGroup[b]) - len(byGroup[a]); d != 0 {
			return d
		}

		return strings.Compare(a, b)
	})

	var rest []*alloc.JobFact
	for i, k := range groups {
		if i >= trendSeries {
			rest = append(rest, byGroup[k]...)

			continue
		}
		total, buckets := bucketsOf(read, bucket, byGroup[k])
		out.Series = append(out.Series, TrendSeries{Group: k, Total: total, Buckets: buckets})
	}
	if len(rest) > 0 {
		total, buckets := bucketsOf(read, bucket, rest)
		out.Series = append(out.Series, TrendSeries{Rest: true, Total: total, Buckets: buckets})
	}

	return out
}

// bucketsOf is facts, each inside read's window, as the whole window and bucket by bucket.
func bucketsOf(read statsRead, bucket time.Duration, facts []*alloc.JobFact) (TrendBucket, []TrendBucket) {
	n := int((read.until.Sub(read.since) + bucket - 1) / bucket)
	groups := make([][]*alloc.JobFact, n)
	for _, f := range facts {
		i := int(f.StartedAt.Sub(read.since) / bucket)
		groups[i] = append(groups[i], f)
	}
	buckets := make([]TrendBucket, 0, n)
	for i, g := range groups {
		buckets = append(buckets, bucketOf(read.since.Add(time.Duration(i)*bucket), g))
	}

	return bucketOf(read.since, facts), buckets
}

// bucketOf is one bucket's figures, by the rules every billet report counts them by.
func bucketOf(start time.Time, facts []*alloc.JobFact) TrendBucket {
	out := TrendBucket{Start: start.Format(time.RFC3339), Jobs: len(facts)}
	waits := make([]alloc.Exemplar, 0, len(facts))
	for _, f := range facts {
		switch f.Result {
		case "succeeded":
			out.Succeeded++
		case "failed":
			out.Failed++
		case "cancelled", "canceled":
			out.Cancelled++
		default:
			out.Other++
		}
		if d, ok := f.Wait().Wait(); ok {
			waits = append(waits, alloc.Exemplar{Value: d, Lease: f.LeaseID})
		}
	}
	if w := alloc.SummarizeDurations(waits); w.Count > 0 {
		out.WaitP50Millis, out.WaitP90Millis = millis(w.P50.Value, true), millis(w.P90.Value, true)
	}
	if r := runsOf(facts); r.Count > 0 {
		out.RunP50Millis, out.RunP90Millis = millis(r.P50.Value, true), millis(r.P90.Value, true)
	}

	return out
}
