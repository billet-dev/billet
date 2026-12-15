package app

import (
	"context"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/rightsize"
)

// rightsizeLedger is what the API's rightsizing reads of the ledger.
type rightsizeLedger interface {
	JobFacts(ctx context.Context, from, until time.Time) ([]alloc.JobFact, bool, error)
	ScopedJobFacts(ctx context.Context, from, until time.Time, scope alloc.ReadScope) ([]alloc.JobFact, bool, error)
	JobDetails(ctx context.Context, from, until time.Time, each func(*alloc.JobDetail) error) error
}

var _ rightsizeLedger = (*alloc.Allocator)(nil)

// edgeRightsize is the API's rightsizing (#519 phase 5): the report `billet jobs rightsize`
// prints, by the same rule (internal/rightsize), over this control plane's tiers.
type edgeRightsize struct {
	jobs  rightsizeLedger
	tiers []config.Tier
}

// Report is the window's rightsizing, every repository's. A window whose jobs the bound cut is
// answered Partial and empty without reading any run's detail: each caller's report is made again
// of their own jobs, and the whole one would be read for nobody.
func (e *edgeRightsize) Report(ctx context.Context, since, until time.Time) (api.RightsizeReport, error) {
	facts, partial, err := e.jobs.JobFacts(ctx, since, until)
	if err != nil {
		return api.RightsizeReport{}, err
	}
	if partial {
		return api.RightsizeReport{Partial: true, Thresholds: rightsize.Thresholds(), Covers: rightsize.Covers,
			Jobs: []api.RightsizeJob{}}, nil
	}

	return e.build(ctx, facts, partial, since, until)
}

// ScopedReport is the window's rightsizing of a scope's jobs alone.
func (e *edgeRightsize) ScopedReport(ctx context.Context, since, until time.Time, scope alloc.ReadScope,
) (api.RightsizeReport, error) {
	facts, partial, err := e.jobs.ScopedJobFacts(ctx, since, until, scope)
	if err != nil {
		return api.RightsizeReport{}, err
	}

	return e.build(ctx, facts, partial, since, until)
}

// positive is v where it is above zero, and null for a figure not recorded.
func positive(v int64) *int64 {
	if v <= 0 {
		return nil
	}

	return &v
}

func (e *edgeRightsize) build(ctx context.Context, facts []alloc.JobFact, partial bool, since, until time.Time,
) (api.RightsizeReport, error) {
	r, err := rightsize.Build(ctx, e.jobs, e.tiers, facts, partial, since, until, nil)
	if err != nil {
		return api.RightsizeReport{}, err
	}

	out := api.RightsizeReport{Partial: r.Partial, Thresholds: rightsize.Thresholds(), Covers: rightsize.Covers,
		Jobs: make([]api.RightsizeJob, 0, len(r.Jobs))}
	for i := range r.Jobs {
		j := &r.Jobs[i]
		rec := ""
		if j.Recommended != nil {
			rec = j.Recommended.Label
		}
		// A COUNT NO HOST MADE IS NULL, never zero: kills only over the runs whose host counts them.
		var kills *int64
		if j.OOMMeasured > 0 {
			k := j.OOMKills
			kills = &k
		}
		out.Jobs = append(out.Jobs, api.RightsizeJob{Repository: j.Repository, Admission: j.Admission,
			Workflow: j.Workflow, Job: j.Job,
			Tier: j.Tier, VCPU: positive(j.VCPU), MemoryBytes: positive(j.Memory), Samples: j.Samples,
			OtherTiers: j.OtherTiers, OtherShapes: j.OtherShapes, NotMeasured: j.NoReport + j.NoSeries + j.Uncovered,
			BusyP90: j.BusyP90, DemandP90: j.DemandP90, GuestP95: j.GuestP95, GuestRuns: j.GuestRuns,
			HostP95: j.HostP95, HostRuns: j.HostRuns, OOMKills: kills, OOMMeasured: j.OOMMeasured,
			PressureP90: j.PressureP90, Recommendation: api.RightsizeRecommendation(j.Recommendation),
			Reason: j.Reason, Confidence: api.RightsizeConfidence(j.Confidence), RecommendedTier: rec,
			MemorySource: api.RightsizeMemorySource(j.MemorySource)})
	}

	return out, nil
}
