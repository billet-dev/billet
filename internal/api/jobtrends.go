package api

import (
	"context"
	"net/http"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/webauth"
)

// trendBuckets is how long each of a window's buckets is: an hour of a day, six hours of a
// week, and a day of thirty.
var trendBuckets = map[string]time.Duration{"24h": time.Hour, "7d": 6 * time.Hour, "30d": 24 * time.Hour}

// trendsPerMinute is how often one person asks for trends a minute, apart from the statistics.
const trendsPerMinute = 30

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
	q, err := readStatsQuery(r)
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

		return trendsOf(q.window, trendBuckets[q.window], read, a.seenFacts(g, q, read))
	}()

	WriteJSON(w, http.StatusOK, out)
}

// trendsOf is the trends of the jobs seen, from a read, in buckets of bucket from its start.
func trendsOf(window string, bucket time.Duration, read statsRead, seen []*alloc.JobFact) JobTrends {
	n := int((read.until.Sub(read.since) + bucket - 1) / bucket)
	out := JobTrends{Window: window, Since: read.since.Format(time.RFC3339), Until: read.until.Format(time.RFC3339),
		BucketMillis: bucket.Milliseconds(), Partial: read.partial, Buckets: make([]TrendBucket, 0, n)}

	groups := make([][]*alloc.JobFact, n)
	var all []*alloc.JobFact
	for _, f := range seen {
		// A JOB OUTSIDE THE WINDOW'S ENDS is in no bucket, whatever the read gave.
		if f.StartedAt.Before(read.since) || !f.StartedAt.Before(read.until) {
			continue
		}
		i := int(f.StartedAt.Sub(read.since) / bucket)
		groups[i] = append(groups[i], f)
		all = append(all, f)
	}
	for i, g := range groups {
		out.Buckets = append(out.Buckets, bucketOf(read.since.Add(time.Duration(i)*bucket), g))
	}
	out.Total = bucketOf(read.since, all)

	return out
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
