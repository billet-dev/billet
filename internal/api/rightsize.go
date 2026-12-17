package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/webauth"
)

// A rightsizing report reads every measured run's detail in the window, seconds of the ledger's
// time on a busy deployment, so one is shared for longer than the statistics: rightsizeShared, and
// kept rightsizeKept, made rightsizeComputing at a time, shared or a caller's own, within
// rightsizeBudget. A caller waits at most rightsizeWait for one, inside the edge's write deadline,
// and is told it is being made past it while the build goes on for whoever asks next.
const (
	rightsizeShared    = 10 * time.Minute
	rightsizeKept      = 20 * time.Minute
	rightsizePerMinute = 10
	rightsizeComputing = 2
	rightsizeBudget    = 3 * time.Minute
	rightsizeWait      = 45 * time.Second
	// rightsizeOwnKept bounds the callers' own reports kept for the shared span.
	rightsizeOwnKept = 64
)

// RightsizeRecommendation is what a job's figures recommend (internal/rightsize's Recommendations, which a
// test holds this set to).
type RightsizeRecommendation string

// The recommendations.
const (
	RecommendSmaller RightsizeRecommendation = "smaller"
	RecommendLarger  RightsizeRecommendation = "larger"
	RecommendKeep    RightsizeRecommendation = "keep"
	RecommendNone    RightsizeRecommendation = "none"
)

// RightsizeConfidence is the confidence a recommendation is made with, by its sample count; empty with none.
type RightsizeConfidence string

// The confidences.
const (
	ConfidenceNone   RightsizeConfidence = ""
	ConfidenceLow    RightsizeConfidence = "low"
	ConfidenceMedium RightsizeConfidence = "medium"
	ConfidenceHigh   RightsizeConfidence = "high"
)

// RightsizeMemorySource is where the memory a recommendation rests on was read; empty for neither.
type RightsizeMemorySource string

// The memory sources.
const (
	MemoryNeither RightsizeMemorySource = ""
	MemoryGuest   RightsizeMemorySource = "guest"
	MemoryHost    RightsizeMemorySource = "host"
)

// RightsizeJob is one job's figures on its current tier and what they recommend, as `billet jobs
// rightsize` decides it (internal/rightsize). A figure with nothing behind it is null, never zero.
type RightsizeJob struct {
	Repository string `json:"repository"`
	// Admission is what a reader is admitted to the job by (#519), never encoded.
	Admission alloc.JobRepository `json:"-"`
	Workflow  string              `json:"workflow"`
	Job       string              `json:"job"`
	// Tier is the current tier, the tier of the job's newest run, and VCPU and MemoryBytes the
	// shape that run was charged, null where it was not recorded.
	Tier        string `json:"tier"`
	VCPU        *int64 `json:"vcpu"`
	MemoryBytes *int64 `json:"memory_bytes"`
	// Samples is the measured runs on that tier at that shape, which the figures are over;
	// OtherTiers and OtherShapes the runs elsewhere; NotMeasured the runs on it that could not be
	// measured (no usage report, no series kept, or a series that did not cover the run).
	Samples     int `json:"samples"`
	OtherTiers  int `json:"other_tiers"`
	OtherShapes int `json:"other_shapes"`
	NotMeasured int `json:"not_measured"`
	// BusyP90 is CPU over the charged vCPUs at p90, and DemandP90 that CPU in whole cores.
	BusyP90   *float64 `json:"busy_p90"`
	DemandP90 *float64 `json:"demand_p90"`
	// GuestP95 is the most memory the job's own VM said it used at p95, over what it saw, over
	// GuestRuns runs, which only ever advises; HostP95 the host's memory peak at p95 over the
	// charged memory, over HostRuns runs.
	GuestP95  *float64 `json:"guest_p95"`
	GuestRuns int      `json:"guest_runs"`
	HostP95   *float64 `json:"host_p95"`
	HostRuns  int      `json:"host_runs"`
	// OOMKills is over the OOMMeasured runs whose host counts them, null where none did; and
	// PressureP90 the share of the lease's life some task stalled for CPU at p90.
	OOMKills    *int64   `json:"oom_kills"`
	OOMMeasured int      `json:"oom_measured"`
	PressureP90 *float64 `json:"pressure_p90"`
	// Recommendation is smaller, larger, keep or none, Reason why, Confidence low, medium or high
	// by the samples, and RecommendedTier the tier to move to, empty when none is named (Reason
	// says why) or none is asked for.
	Recommendation  RightsizeRecommendation `json:"recommendation"`
	Reason          string                  `json:"reason"`
	Confidence      RightsizeConfidence     `json:"confidence"`
	RecommendedTier string                  `json:"recommended_tier"`
	// MemorySource is guest when the memory a recommendation rests on is the VM's own, host when
	// it is the host's, and empty for neither.
	MemorySource RightsizeMemorySource `json:"memory_source"`
}

// RightsizeReport is a tier recommended for each job the caller may see that started in a window.
type RightsizeReport struct {
	// Window is the window asked for, and Since and Until its ends, RFC 3339 in UTC.
	Window string `json:"window"`
	Since  string `json:"since"`
	Until  string `json:"until"`
	// Partial says the jobs the caller may see in the window are more than one read takes, so
	// their oldest are left out.
	Partial bool `json:"partial"`
	// Thresholds and Covers say what a recommendation is made by and what the figures are.
	Thresholds string         `json:"thresholds"`
	Covers     string         `json:"covers"`
	Jobs       []RightsizeJob `json:"jobs"`
}

// Rightsizer makes the rightsizing reports (internal/rightsize), from the ledger, through the
// edge: the window's every repository's, and one of owners' and repos' jobs alone. A report of a
// window whose jobs a bound cut holds no job and says Partial: it is made again of a caller's own.
// Since and Until in a report are not read: the API sets them.
type Rightsizer interface {
	Report(ctx context.Context, since, until time.Time) (RightsizeReport, error)
	ScopedReport(ctx context.Context, since, until time.Time, scope alloc.ReadScope) (RightsizeReport, error)
}

// ownReports keeps the callers' own reports for the shared span, by window and scope, so a
// caller who asks again is not made one again; at most rightsizeOwnKept, the oldest let go.
type ownReports struct {
	mu   sync.Mutex
	held map[string]windowRead[RightsizeReport]
}

func (o *ownReports) get(key string, now time.Time) (windowRead[RightsizeReport], bool) {
	o.mu.Lock()
	defer o.mu.Unlock()

	r, ok := o.held[key]
	if !ok || now.Sub(r.readAt) < 0 || now.Sub(r.readAt) >= rightsizeShared {
		delete(o.held, key)

		return windowRead[RightsizeReport]{}, false
	}

	return r, true
}

func (o *ownReports) put(key string, r windowRead[RightsizeReport]) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if len(o.held) >= rightsizeOwnKept {
		oldest := ""
		for k, v := range o.held {
			if oldest == "" || v.readAt.Before(o.held[oldest].readAt) {
				oldest = k
			}
		}
		delete(o.held, oldest)
	}
	o.held[key] = r
}

// WithRightsize answers rightsizing, where the edge makes it.
func WithRightsize(r Rightsizer) Option {
	return func(a *API) {
		a.rightsize = r
		a.rightsizes = newSharedRead[RightsizeReport](a.now, rightsizeShared, rightsizeKept, rightsizePerMinute,
			rightsizeComputing, rightsizeBudget)
		a.ownRightsizes = &ownReports{held: map[string]windowRead[RightsizeReport]{}}
	}
}

var (
	refuseRightsizeTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"too many requests for rightsizing just now; try again in a minute"}
	refuseRightsizeUnreadable = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the jobs' rightsizing could not be read; try again"}
	refuseRightsizeMaking = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the jobs' rightsizing is being made; try again in a minute"}
	refuseRightsizeNone = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane makes no rightsizing"}
)

// gatedRightsize runs build under one of the rightsizing's computing places, waiting at most ctx.
func (a *API) gatedRightsize(ctx context.Context, build func() (RightsizeReport, error)) (RightsizeReport, error) {
	select {
	case a.rightsizes.computing <- struct{}{}:
	case <-ctx.Done():
		return RightsizeReport{}, ctx.Err()
	}
	defer func() { <-a.rightsizes.computing }()

	return build()
}

// ownRightsize is the caller's own report of read's window: kept from a request before within
// the shared span, or made now under a computing place.
func (a *API) ownRightsize(ctx context.Context, g *webauth.Grant, window string, read windowRead[RightsizeReport],
) (windowRead[RightsizeReport], error) {
	// KEYED BY WHAT IS READ (#519): the ids, and the names read for jobs not proved, so two grants
	// naming one repository GitHub knows by two ids, or one shown jobs not proved and one not, are two.
	scope := a.readScopeOf(g)
	key := window + "\x00" + strings.Join(scope.Owners, ",") + "\x00" + strings.Join(scope.Repos, ",") +
		"\x00" + fmt.Sprint(scope.OwnerIDs) + "\x00" + fmt.Sprint(scope.RepositoryIDs)
	if r, ok := a.ownRightsizes.get(key, a.now()); ok {
		return r, nil
	}
	rep, err := a.gatedRightsize(ctx, func() (RightsizeReport, error) {
		return a.rightsize.ScopedReport(ctx, read.since, read.until, scope)
	})
	if err != nil {
		return windowRead[RightsizeReport]{}, err
	}
	own := windowRead[RightsizeReport]{value: rep, partial: rep.Partial, since: read.since, until: read.until,
		readAt: a.now()}
	a.ownRightsizes.put(key, own)

	return own, nil
}

// jobRightsize answers a tier recommended for each job the caller may see, from one report of the
// window shared by every caller and scoped after it, or, where that report's jobs were cut or it
// could not be made, from one of the caller's own jobs alone.
func (a *API) jobRightsize(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	if a.rightsize == nil {
		a.writeRefusal(w, refuseRightsizeNone)

		return
	}
	q, err := readStatsQuery(r)
	if err != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, err.Error())

		return
	}
	if q.compare {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "rightsizing takes no compare")

		return
	}
	if !a.rightsizes.people.take(personKey(g)) {
		a.writeRefusal(w, refuseRightsizeTooMany)

		return
	}

	// INSIDE THE EDGE'S WRITE DEADLINE: a build that takes longer goes on for whoever asks next.
	ctx, cancel := context.WithTimeout(r.Context(), rightsizeWait)
	defer cancel()

	read, err := a.rightsizes.read(ctx, q.window, q.span,
		func(fctx context.Context, since, until time.Time) (RightsizeReport, bool, error) {
			rep, err := a.gatedRightsize(fctx, func() (RightsizeReport, error) {
				return a.rightsize.Report(fctx, since, until)
			})

			return rep, rep.Partial, err
		})
	switch {
	case r.Context().Err() != nil:
		return
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil:
		a.writeRefusal(w, refuseRightsizeMaking)

		return
	case err != nil:
		// THE WHOLE WINDOW'S REPORT COULD NOT BE MADE, perhaps for a run of another's that could
		// not be read: the caller's own is made, and only its failure is theirs to be told.
		read = windowRead[RightsizeReport]{partial: true, since: a.now().UTC().Add(-q.span), until: a.now().UTC()}
	}

	// A WINDOW CUT BY EVERY REPOSITORY'S JOBS, or one whose report could not be made, IS MADE AGAIN
	// OF THE CALLER'S OWN, as the statistics are, so neither the recommendations nor whether they
	// are partial say anything of another's.
	if read.partial {
		if read, err = a.ownRightsize(ctx, g, q.window, read); err != nil {
			switch {
			case r.Context().Err() != nil:
			case ctx.Err() != nil:
				a.writeRefusal(w, refuseRightsizeMaking)
			default:
				a.writeRefusal(w, refuseRightsizeUnreadable)
			}

			return
		}
	}

	// THE GRANT AGAIN, as the answer is written: one ended while it was made is told so, never
	// shown what it no longer may see.
	if refusal := afterRead(r.Context(), g, a.now()); refusal != nil {
		a.writeRefusal(w, refusal)

		return
	}

	WriteJSON(w, http.StatusOK, a.rightsizeFor(g, q, read))
}

// rightsizeFor is the report's jobs the grant sees and the caller asked for, by repository and
// current tier, under the read's window.
func (a *API) rightsizeFor(g *webauth.Grant, q statsQuery, read windowRead[RightsizeReport]) RightsizeReport {
	admit := a.admitJobs(g)
	out := RightsizeReport{Window: q.window, Since: read.since.Format(time.RFC3339),
		Until: read.until.Format(time.RFC3339), Partial: read.partial, Thresholds: read.value.Thresholds,
		Covers: read.value.Covers, Jobs: []RightsizeJob{}}
	for i := range read.value.Jobs {
		j := &read.value.Jobs[i]
		if admit(j.Admission) && (q.repository == "" || strings.EqualFold(j.Repository, q.repository)) &&
			(q.tier == "" || j.Tier == q.tier) {
			out.Jobs = append(out.Jobs, *j)
		}
	}

	return out
}
