package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/api"
)

const rightsizePath = "/api/v1/jobs/rightsize"

// fakeRightsizer answers its reports, counting each, and the scopes it was asked for.
type fakeRightsizer struct {
	report api.RightsizeReport
	scoped api.RightsizeReport
	err    error
	reads  int
	scopes [][]string
}

func (f *fakeRightsizer) Report(context.Context, time.Time, time.Time) (api.RightsizeReport, error) {
	f.reads++

	return f.report, f.err
}

func (f *fakeRightsizer) ScopedReport(_ context.Context, _, _ time.Time, owners, repos []string,
) (api.RightsizeReport, error) {
	f.scopes = append(f.scopes, append(append([]string{}, owners...), repos...))

	return f.scoped, f.err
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

	return api.RightsizeJob{Repository: repo, Workflow: repo + "/.github/workflows/ci.yml", Job: "test", Tier: tier,
		VCPU: 8, MemoryBytes: 16 << 30, Samples: 40, BusyP90: &busy, Recommendation: rec, Confidence: "medium"}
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

	code, body = get(t, a, grantFor(t, "acme/web"), rightsizePath, rightsizePath+"?window=7d&repository=ACME/web&tier=small")
	if r := rightsizeOf(t, code, body); len(r.Jobs) != 1 || r.Jobs[0].Repository != "acme/web" {
		t.Errorf("narrowed: %+v; want acme/web's one job", r.Jobs)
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
	if len(f.scopes) != 1 || f.scopes[0][0] != "acme/api" {
		t.Errorf("the scoped report was asked for %v; want the caller's scope", f.scopes)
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
	if code, body := get(t, rightsizeAPI(t, &fakeRightsizer{err: errors.New("locked")}), g, rightsizePath, rightsizePath); code != http.StatusServiceUnavailable ||
		codeOf(t, body) != api.CodeUnavailable {
		t.Errorf("a failed read: %d %s; want 503", code, body)
	}
	for _, target := range []string{rightsizePath + "?window=1y", rightsizePath + "?compare=before"} {
		if code, _ := get(t, rightsizeAPI(t, &fakeRightsizer{}), g, rightsizePath, target); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", target, code)
		}
	}
}
