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
	ScopedJobFacts(ctx context.Context, from, until time.Time, owners, repos []string) ([]alloc.JobFact, bool, error)
	JobDetails(ctx context.Context, from, until time.Time, each func(*alloc.JobDetail) error) error
}

var _ rightsizeLedger = (*alloc.Allocator)(nil)

// edgeRightsize is the API's rightsizing (#519 phase 5): the report `billet jobs rightsize`
// prints, by the same rule (internal/rightsize), over this control plane's tiers.
type edgeRightsize struct {
	jobs  rightsizeLedger
	tiers []config.Tier
}

// Report is the window's rightsizing, every repository's.
func (e *edgeRightsize) Report(ctx context.Context, since, until time.Time) (api.RightsizeReport, error) {
	facts, partial, err := e.jobs.JobFacts(ctx, since, until)
	if err != nil {
		return api.RightsizeReport{}, err
	}

	return e.build(ctx, facts, partial, since, until)
}

// ScopedReport is the window's rightsizing of owners' and repos' jobs alone.
func (e *edgeRightsize) ScopedReport(ctx context.Context, since, until time.Time, owners, repos []string,
) (api.RightsizeReport, error) {
	facts, partial, err := e.jobs.ScopedJobFacts(ctx, since, until, owners, repos)
	if err != nil {
		return api.RightsizeReport{}, err
	}

	return e.build(ctx, facts, partial, since, until)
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
		out.Jobs = append(out.Jobs, api.RightsizeJob{Repository: j.Repository, Workflow: j.Workflow, Job: j.Job,
			Tier: j.Tier, VCPU: j.VCPU, MemoryBytes: j.Memory, Samples: j.Samples, OtherTiers: j.OtherTiers,
			OtherShapes: j.OtherShapes, NotMeasured: j.NoReport + j.NoSeries + j.Uncovered, BusyP90: j.BusyP90,
			DemandP90: j.DemandP90, GuestP95: j.GuestP95, HostP95: j.HostP95, OOMKills: j.OOMKills,
			PressureP90: j.PressureP90, Recommendation: j.Recommendation, Reason: j.Reason,
			Confidence: j.Confidence, RecommendedTier: rec, MemorySource: j.MemorySource})
	}

	return out, nil
}
