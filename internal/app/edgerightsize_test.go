package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/rightsize"
)

// fakeRightsizeLedger answers the window's jobs, a scope's, and no run's detail.
type fakeRightsizeLedger struct {
	facts, scoped []alloc.JobFact
	partial       bool
	err           error
	scopesAsked   [][]string
	detailReads   int
}

func (f *fakeRightsizeLedger) JobFacts(context.Context, time.Time, time.Time) ([]alloc.JobFact, bool, error) {
	return f.facts, f.partial, f.err
}

func (f *fakeRightsizeLedger) ScopedJobFacts(_ context.Context, _, _ time.Time, scope alloc.ReadScope,
) ([]alloc.JobFact, bool, error) {
	f.scopesAsked = append(f.scopesAsked, append(append([]string{}, scope.Owners...), scope.Repos...))

	return f.scoped, false, f.err
}

func (f *fakeRightsizeLedger) JobDetails(context.Context, time.Time, time.Time, func(*alloc.JobDetail) error) error {
	f.detailReads++

	return nil
}

// THE API'S RIGHTSIZING IS `billet jobs rightsize`'s RULE (#519 phase 5): each job of the window by
// repository, workflow and job, on the tier of its newest run, its runs that could not be measured
// counted as such and nothing recommended from them; the rule's thresholds and what it covers said.
func TestTheEdgesRightsizingIsTheCommandsRule(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC)
	run := func(lease, repo string) alloc.JobFact {
		return alloc.JobFact{LeaseID: lease, Repo: repo, Tier: "large", JobName: "test", Result: "succeeded",
			WorkflowRef: repo + "/.github/workflows/ci.yml@refs/heads/main", StartedAt: at,
			ResultAt: at.Add(time.Minute), VCPU: 8, Memory: int64(16 * config.GiB)}
	}
	ledger := &fakeRightsizeLedger{facts: []alloc.JobFact{run("l1", "acme/api"), run("l2", "acme/api"),
		run("l3", "acme/web")}, partial: true, scoped: []alloc.JobFact{run("l4", "acme/web")}}
	e := &edgeRightsize{jobs: ledger, tiers: []config.Tier{{Label: "large", VCPU: 8, Memory: 16 * config.GiB}}}

	// A CUT WINDOW IS ANSWERED PARTIAL AND EMPTY, its runs' detail read for nobody.
	r, err := e.Report(t.Context(), at.Add(-time.Hour), at.Add(time.Hour))
	if err != nil || !r.Partial || len(r.Jobs) != 0 || ledger.detailReads != 0 {
		t.Fatalf("a cut window: %+v, %v, %d detail reads; want partial, empty, none read", r, err, ledger.detailReads)
	}

	ledger.partial = false
	r, err = e.Report(t.Context(), at.Add(-time.Hour), at.Add(time.Hour))
	if err != nil {
		t.Fatalf("Report: %v", err)
	}
	if r.Partial || r.Thresholds != rightsize.Thresholds() || r.Covers != rightsize.Covers || len(r.Jobs) != 2 {
		t.Fatalf("report = %+v; want whole, the rule's words and two jobs", r)
	}
	api0 := r.Jobs[0]
	if api0.Repository != "acme/api" || api0.Workflow != "acme/api/.github/workflows/ci.yml" || api0.Tier != "large" ||
		api0.VCPU == nil || *api0.VCPU != 8 || api0.NotMeasured != 2 || api0.Samples != 0 ||
		api0.Recommendation != rightsize.None || api0.RecommendedTier != "" || api0.BusyP90 != nil ||
		api0.OOMKills != nil || api0.OOMMeasured != 0 {
		t.Errorf("acme/api's job = %+v; want two runs not measured, nothing recommended from them, no kills counted", api0)
	}

	scoped, err := e.ScopedReport(t.Context(), at.Add(-time.Hour), at.Add(time.Hour),
		alloc.ReadScope{Repos: []string{"acme/web"}})
	if err != nil || scoped.Partial || len(scoped.Jobs) != 1 || scoped.Jobs[0].Repository != "acme/web" ||
		len(ledger.scopesAsked) != 1 || ledger.scopesAsked[0][0] != "acme/web" {
		t.Errorf("scoped = %+v, %v (asked %v); want acme/web's job alone, whole", scoped, err, ledger.scopesAsked)
	}

	if _, err := (&edgeRightsize{jobs: &fakeRightsizeLedger{err: errors.New("locked")}}).Report(t.Context(), at, at); err == nil {
		t.Error("a failed read made a report")
	}
}
