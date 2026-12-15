package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
)

const rightsizePath = "/api/v1/jobs/rightsize"

// fakeRightsizer answers its reports, counting each, and the scopes it was asked for.
type fakeRightsizer struct {
	report    api.RightsizeReport
	scoped    api.RightsizeReport
	err       error
	scopedErr error
	reads     int
	scopes    []alloc.ReadScope
	// onReport runs as the shared report is made.
	onReport func()
}

func (f *fakeRightsizer) Report(context.Context, time.Time, time.Time) (api.RightsizeReport, error) {
	f.reads++
	if f.onReport != nil {
		f.onReport()
	}

	return provedReport(f.report), f.err
}

func (f *fakeRightsizer) ScopedReport(_ context.Context, _, _ time.Time, scope alloc.ReadScope,
) (api.RightsizeReport, error) {
	f.scopes = append(f.scopes, scope)

	return provedReport(f.scoped), f.scopedErr
}

func rightsizeAPI(t *testing.T, r api.Rightsizer) *api.API {
	t.Helper()

	opts := []api.Option{}
	if r != nil {
		opts = append(opts, api.WithRightsize(r))
	}
	a, err := api.New(&fakeJobs{}, nil, nil, nil, func() time.Time { return now }, opts...)
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}

	return a
}

func rightsizeOf(t *testing.T, code int, body []byte) api.RightsizeReport {
	t.Helper()

	var r api.RightsizeReport
	if err := json.Unmarshal(body, &r); err != nil || code != http.StatusOK {
		t.Fatalf("%d %v %s", code, err, body)
	}

	return r
}

func sized(repo, tier, rec string) api.RightsizeJob {
	busy := 0.2

	vcpu, memory := int64(8), int64(16<<30)

	return api.RightsizeJob{Repository: repo, Workflow: repo + "/.github/workflows/ci.yml", Job: "test", Tier: tier,
		VCPU: &vcpu, MemoryBytes: &memory, Samples: 40, BusyP90: &busy, Recommendation: api.RightsizeRecommendation(rec), Confidence: "medium"}
}

// RIGHTSIZING IS ONE REPORT A WINDOW, SCOPED TO WHAT THE CALLER MAY SEE (#519 phase 5): another's
// repository's jobs are never answered, a second caller reads no second report, and a narrowing by
// repository and tier holds.
func TestRightsizingIsTheCallersJobsFromOneReport(t *testing.T) {
	t.Parallel()

	f := &fakeRightsizer{report: api.RightsizeReport{Thresholds: "the rule", Covers: "what it covers",
		Jobs: []api.RightsizeJob{sized("acme/api", "large", "smaller"), sized("acme/web", "small", "keep"),
			sized("globex/secret", "large", "larger")}}}
	a := rightsizeAPI(t, f)

	code, body := get(t, a, grantFor(t, "acme/api", "acme/web"), rightsizePath, rightsizePath+"?window=7d")
	r := rightsizeOf(t, code, body)
	if len(r.Jobs) != 2 || r.Jobs[0].Repository != "acme/api" || r.Jobs[1].Repository != "acme/web" ||
		r.Thresholds != "the rule" || r.Covers != "what it covers" || r.Partial || r.Window != "7d" {
		t.Fatalf("answered %+v; want acme/api's and acme/web's jobs, the rule and what it covers", r)
	}
	if r.Jobs[0].Recommendation != "smaller" || r.Jobs[0].BusyP90 == nil || *r.Jobs[0].BusyP90 != 0.2 {
		t.Errorf("acme/api's job = %+v", r.Jobs[0])
	}

	// EACH NARROWING ALONE, by a caller who sees both: the repository, without case, and the tier.
	both := grantFor(t, "acme/api", "acme/web")
	code, body = get(t, a, both, rightsizePath, rightsizePath+"?window=7d&repository=ACME/web")
	if r := rightsizeOf(t, code, body); len(r.Jobs) != 1 || r.Jobs[0].Repository != "acme/web" {
		t.Errorf("by repository: %+v; want acme/web's one job", r.Jobs)
	}
	code, body = get(t, a, both, rightsizePath, rightsizePath+"?window=7d&tier=large")
	if r := rightsizeOf(t, code, body); len(r.Jobs) != 1 || r.Jobs[0].Repository != "acme/api" {
		t.Errorf("by tier: %+v; want acme/api's one job on large", r.Jobs)
	}
	if f.reads != 1 || len(f.scopes) != 0 {
		t.Errorf("read %d reports and %d scoped ones; want one shared report and no other", f.reads, len(f.scopes))
	}
}

// A REPORT CUT BY EVERY REPOSITORY'S JOBS IS MADE AGAIN OF THE CALLER'S OWN, and says partial
// only when their own were cut.
func TestRightsizingOfACutWindowIsTheCallersOwn(t *testing.T) {
	t.Parallel()

	f := &fakeRightsizer{report: api.RightsizeReport{Partial: true, Jobs: []api.RightsizeJob{sized("globex/secret", "large", "larger")}},
		scoped: api.RightsizeReport{Jobs: []api.RightsizeJob{sized("acme/api", "large", "smaller")}}}
	a := rightsizeAPI(t, f)

	code, body := get(t, a, grantFor(t, "acme/api"), rightsizePath, rightsizePath+"?window=30d")
	r := rightsizeOf(t, code, body)
	if r.Partial || len(r.Jobs) != 1 || r.Jobs[0].Repository != "acme/api" {
		t.Errorf("answered %+v; want acme/api's job from its own report, whole", r)
	}
	if len(f.scopes) != 1 || len(f.scopes[0].RepositoryIDs) != 1 ||
		f.scopes[0].RepositoryIDs[0] != idsOf("acme/api").RepositoryID {
		t.Errorf("the scoped report was asked for %+v; want the caller's scope, by GitHub's id", f.scopes)
	}
}

// RIGHTSIZING THAT CANNOT BE MADE IS SAID, never an empty report: none where the edge makes none,
// and could-not-tell on a failed read; a request it does not take is refused.
func TestRightsizingThatCannotBeMadeIsSaid(t *testing.T) {
	t.Parallel()

	g := grantFor(t, "acme/api")
	if code, body := get(t, rightsizeAPI(t, nil), g, rightsizePath, rightsizePath); code != http.StatusNotImplemented ||
		codeOf(t, body) != api.CodeNotOffered {
		t.Errorf("no rightsizing: %d %s; want 501", code, body)
	}
	failing := &fakeRightsizer{err: errors.New("locked"), scopedErr: errors.New("locked")}
	if code, body := get(t, rightsizeAPI(t, failing), g, rightsizePath, rightsizePath); code != http.StatusServiceUnavailable ||
		codeOf(t, body) != api.CodeUnavailable {
		t.Errorf("a failed read: %d %s; want 503", code, body)
	}
	for _, target := range []string{rightsizePath + "?window=1y", rightsizePath + "?compare=before"} {
		if code, _ := get(t, rightsizeAPI(t, &fakeRightsizer{}), g, rightsizePath, target); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", target, code)
		}
	}
}

// A WHOLE WINDOW'S REPORT THAT COULD NOT BE MADE IS MADE AGAIN OF THE CALLER'S OWN: a run of
// another's that could not be read fails nobody else, and only the caller's own failing is said.
func TestRightsizingThatFailedWholeIsMadeOfTheCallersOwn(t *testing.T) {
	t.Parallel()

	f := &fakeRightsizer{err: errors.New("a series that does not decode"),
		scoped: api.RightsizeReport{Jobs: []api.RightsizeJob{sized("acme/api", "large", "keep")}}}
	a := rightsizeAPI(t, f)

	code, body := get(t, a, grantFor(t, "acme/api"), rightsizePath, rightsizePath)
	r := rightsizeOf(t, code, body)
	if r.Partial || len(r.Jobs) != 1 || r.Jobs[0].Repository != "acme/api" || len(f.scopes) != 1 {
		t.Errorf("answered %+v (scoped %v); want the caller's own report", r, f.scopes)
	}

	// ASKED AGAIN, THE CALLER'S OWN IS KEPT, not made again.
	get(t, a, grantFor(t, "acme/api"), rightsizePath, rightsizePath)
	if len(f.scopes) != 1 {
		t.Errorf("the caller's own report was made %d times; want once, kept", len(f.scopes))
	}
}

// A GRANT ENDED WHILE ITS REPORT WAS MADE IS TOLD SO, never shown what it no longer may see.
func TestRightsizingToAnEndedGrantIsRefused(t *testing.T) {
	t.Parallel()

	g := grantFor(t, "acme/api")
	f := &fakeRightsizer{report: api.RightsizeReport{Jobs: []api.RightsizeJob{sized("acme/api", "large", "keep")}},
		onReport: g.End}
	code, body := get(t, rightsizeAPI(t, f), g, rightsizePath, rightsizePath)
	if code != http.StatusUnauthorized || codeOf(t, body) != api.CodeUnauthenticated {
		t.Errorf("a grant ended while its report was made: %d %s; want 401", code, body)
	}
}
