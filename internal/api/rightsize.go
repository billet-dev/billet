package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/webauth"
)

// A rightsizing report reads every measured run's detail in the window, seconds of the ledger's
// time on a busy deployment, so one is shared for longer than the statistics: rightsizeShared, and
// kept rightsizeKept, read a few at a time within rightsizeBudget.
const (
	rightsizeShared    = 10 * time.Minute
	rightsizeKept      = 20 * time.Minute
	rightsizePerMinute = 10
	rightsizeComputing = 2
	rightsizeBudget    = 3 * time.Minute
)

// RightsizeJob is one job's figures on its current tier and what they recommend, as `billet jobs
// rightsize` decides it (internal/rightsize). A figure with nothing behind it is null, never zero.
type RightsizeJob struct {
	Repository string `json:"repository"`
	Workflow   string `json:"workflow"`
	Job        string `json:"job"`
	// Tier is the current tier, the tier of the job's newest run, and VCPU and MemoryBytes the
	// shape that run was charged.
	Tier        string `json:"tier"`
	VCPU        int64  `json:"vcpu"`
	MemoryBytes int64  `json:"memory_bytes"`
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
	// GuestP95 is the most memory the job's own VM said it used at p95, over what it saw, which
	// only ever advises; HostP95 the host's memory peak at p95 over the charged memory.
	GuestP95 *float64 `json:"guest_p95"`
	HostP95  *float64 `json:"host_p95"`
	// OOMKills is over the runs whose host counts them, and PressureP90 the share of the lease's
	// life some task stalled for CPU at p90.
	OOMKills    int64    `json:"oom_kills"`
	PressureP90 *float64 `json:"pressure_p90"`
	// Recommendation is smaller, larger, keep or none, Reason why, Confidence low, medium or high
	// by the samples, and RecommendedTier the tier to move to, empty when none fits or none is
	// asked for.
	Recommendation  string `json:"recommendation"`
	Reason          string `json:"reason"`
	Confidence      string `json:"confidence"`
	RecommendedTier string `json:"recommended_tier"`
	// MemorySource is guest when the memory a recommendation rests on is the VM's own, host when
	// it is the host's, and empty for neither.
	MemorySource string `json:"memory_source"`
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
// edge: the window's every repository's, and one of owners' and repos' jobs alone, read again
// when the shared read was cut. Since and Until in a report are not read: the API sets them.
type Rightsizer interface {
	Report(ctx context.Context, since, until time.Time) (RightsizeReport, error)
	ScopedReport(ctx context.Context, since, until time.Time, owners, repos []string) (RightsizeReport, error)
}

// WithRightsize answers rightsizing, where the edge makes it.
func WithRightsize(r Rightsizer) Option {
	return func(a *API) {
		a.rightsize = r
		a.rightsizes = newSharedRead[RightsizeReport](a.now, rightsizeShared, rightsizeKept, rightsizePerMinute,
			rightsizeComputing, rightsizeBudget)
	}
}

var (
	refuseRightsizeTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"too many requests for rightsizing just now; try again in a minute"}
	refuseRightsizeUnreadable = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the jobs' rightsizing could not be read; try again"}
	refuseRightsizeNone = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane makes no rightsizing"}
)

// jobRightsize answers a tier recommended for each job the caller may see, from one report of the
// window shared by every caller and scoped after it, or, where that report's jobs were cut, from
// one of the caller's own jobs alone.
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

	read, err := a.rightsizes.read(r.Context(), q.window, q.span,
		func(ctx context.Context, since, until time.Time) (RightsizeReport, bool, error) {
			rep, err := a.rightsize.Report(ctx, since, until)

			return rep, rep.Partial, err
		})
	switch {
	case r.Context().Err() != nil:
		return
	case err != nil:
		a.writeRefusal(w, refuseRightsizeUnreadable)

		return
	}

	// A WINDOW CUT BY EVERY REPOSITORY'S JOBS IS MADE AGAIN OF THE CALLER'S OWN, as the statistics
	// are, so neither the recommendations nor whether they are partial say anything of another's.
	if read, err = ownRead(r.Context(), g, read, a.rightsizes.computing,
		func(ctx context.Context, since, until time.Time, owners, repos []string) (RightsizeReport, bool, error) {
			rep, err := a.rightsize.ScopedReport(ctx, since, until, owners, repos)

			return rep, rep.Partial, err
		}); err != nil {
		if r.Context().Err() == nil {
			a.writeRefusal(w, refuseRightsizeUnreadable)
		}

		return
	}

	WriteJSON(w, http.StatusOK, rightsizeFor(g, q, read))
}

// rightsizeFor is the report's jobs the grant sees and the caller asked for, by repository and
// current tier, under the read's window.
func rightsizeFor(g *webauth.Grant, q statsQuery, read windowRead[RightsizeReport]) RightsizeReport {
	scope := g.Scope()
	out := RightsizeReport{Window: q.window, Since: read.since.Format(time.RFC3339),
		Until: read.until.Format(time.RFC3339), Partial: read.partial, Thresholds: read.value.Thresholds,
		Covers: read.value.Covers, Jobs: []RightsizeJob{}}
	for i := range read.value.Jobs {
		j := &read.value.Jobs[i]
		if scope.Sees(j.Repository) && (q.repository == "" || strings.EqualFold(j.Repository, q.repository)) &&
			(q.tier == "" || j.Tier == q.tier) {
			out.Jobs = append(out.Jobs, *j)
		}
	}

	return out
}
