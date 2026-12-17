package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/webauth"
)

// admittingAlerts answers the notices whose job the admit hook admits, as the ledger's read does.
type admittingAlerts struct {
	notices    []api.AlertNoticeSource
	admissions []alloc.JobRepository
}

func (f *admittingAlerts) Read(_ context.Context, admit func(alloc.JobRepository) bool, _ int,
) ([]api.AlertRuleSource, []api.AlertNoticeSource, error) {
	var out []api.AlertNoticeSource
	for i := range f.notices {
		if admit(f.admissions[i]) {
			out = append(out, f.notices[i])
		}
	}

	return nil, out, nil
}

// reuseCase is one name, acme/api, held by two repositories GitHub knows apart: its earlier holder's job
// (old), its later holder's (kept) and a job whose repository's ids were never proved (unproved), each
// on a tier, a workflow and a job name that say which, so an answer naming one says so.
type reuseCase struct {
	api                                    *api.API
	old, kept, unproved                    string
	oldRun, keptRun, unprovedRun           int64
	oldAdmission, keptAdmission, unproved_ alloc.JobRepository
}

func newReuseCase(t *testing.T) *reuseCase {
	t.Helper()

	c := &reuseCase{old: lease(101), kept: lease(102), unproved: lease(103), oldRun: 30, keptRun: 31, unprovedRun: 32,
		oldAdmission:  alloc.JobRepository{Name: "acme/api", IDs: alloc.RepositoryIDs{RepositoryID: 111, OwnerID: 10}},
		keptAdmission: alloc.JobRepository{Name: "acme/api", IDs: alloc.RepositoryIDs{RepositoryID: 222, OwnerID: 10}},
		unproved_:     unproved("acme/api")}

	type job struct {
		lease, tier string
		run         int64
		admission   alloc.JobRepository
	}
	jobs := []job{{c.old, "leak-old", c.oldRun, c.oldAdmission}, {c.kept, "kept-new", c.keptRun, c.keptAdmission},
		{c.unproved, "leak-unproved", c.unprovedRun, c.unproved_}}

	at := now.Add(-time.Hour)
	fake := &fakeJobs{records: map[string]jobrecord.Record{}, seriesRepo: map[string]string{},
		seriesAdmission: map[string]alloc.JobRepository{}}
	logs := &fakeLogs{repo: map[string]string{}, admission: map[string]alloc.JobRepository{}}
	alerts := &admittingAlerts{}
	report := api.RightsizeReport{}
	for _, j := range jobs {
		workflow := "acme/api/.github/workflows/" + j.tier + ".yml@refs/heads/main"
		fake.rows = append(fake.rows, alloc.JobSummary{LeaseID: j.lease, Tier: j.tier, Repo: "acme/api",
			Admission: j.admission, WorkflowRef: workflow, JobName: j.tier, GitHubRunID: j.run, RunAttempt: 1,
			Result: "succeeded", QueuedAt: stamp(at), AssignedAt: stamp(at), StartedAt: stamp(at),
			ResultAt: stamp(at.Add(time.Minute))})
		fake.facts = append(fake.facts, alloc.JobFact{LeaseID: j.lease, Tier: j.tier, Repo: "acme/api",
			Admission: j.admission, WorkflowRef: workflow, JobName: j.tier, RunID: j.run, Result: "succeeded",
			StartedAt: at, ResultAt: at.Add(time.Minute)})
		fake.counts = append(fake.counts, alloc.JobStateCount{Repo: "acme/api", Admission: j.admission, Tier: j.tier,
			Result: "succeeded", Concluded: true, Started: true, Jobs: 1})
		rec := jobrecord.Build(jobrecord.Parts{Job: alloc.JobRecord{LeaseID: j.lease, Tier: j.tier, Repo: "acme/api",
			GitHubRunID: j.run}})
		rec.Admission = j.admission
		fake.records[j.lease] = rec
		fake.seriesRepo[j.lease], fake.seriesAdmission[j.lease] = "acme/api", j.admission
		logs.repo[j.lease], logs.admission[j.lease] = "acme/api", j.admission
		logs.indexed = append(logs.indexed, api.FoundLine{Lease: j.lease, Line: 1, ReceivedAt: at, StepName: j.tier})
		alerts.notices = append(alerts.notices, api.AlertNoticeSource{Rule: "deploys", Lease: j.lease,
			Condition: "failed", State: alloc.AlertNoticeDelivered, Repository: "acme/api", CreatedAt: at, Admission: j.admission})
		alerts.admissions = append(alerts.admissions, j.admission)
		report.Jobs = append(report.Jobs, api.RightsizeJob{Repository: "acme/api", Admission: j.admission,
			Workflow: workflow, Job: j.tier, Tier: j.tier, Recommendation: "none"})
	}

	a, err := api.New(fake, nil, nil, nil, func() time.Time { return now }, api.WithJobLogs(logs),
		api.WithJobTerminals(&fakeTerminals{}), api.WithAlerts(alerts),
		api.WithRightsize(&fakeRightsizer{report: report, scoped: report}),
		api.WithFleet(&fakeFleet{}, func(id int64) bool { return id == 77 }, false))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	c.api = a

	return c
}

// laterHolder is a reader of the name's later holder: GitHub's ids for it, the repository's own and its
// owner's, and no other; fleet says they see the fleet.
func laterHolder(t *testing.T, fleet bool) *webauth.Grant {
	t.Helper()

	id := "9"
	if fleet {
		id = "77"
	}
	g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "octocat", SubjectID: id, SessionID: lease(990)},
		webauth.NewScopeOf(nil, []webauth.Repository{{Name: "acme/api", ID: 222, OwnerID: 10}}), now.Add(time.Hour))
	t.Cleanup(g.End)

	return g
}

// A NAME'S LATER HOLDER SEES NONE OF ITS EARLIER HOLDER'S JOBS, ON ANY JOBS ROUTE (#519): one name held
// by two repositories GitHub knows apart, and a reader granted the later by GitHub's ids is shown the
// later holder's job and never the earlier's, nor a job whose repository's ids were never proved unless
// they see the fleet. Every route of the jobs' history is in the table, so a route added without its row
// fails here.
func TestANamesLaterHolderSeesNoneOfItsEarlierHoldersJobs(t *testing.T) {
	t.Parallel()

	c := newReuseCase(t)

	// one is a route answering one job: the kept job answers, the old and the unproved do not.
	oneAnswering := func(suffix string, unprovedToFleet int) func(t *testing.T, g *webauth.Grant, fleet bool) {
		return func(t *testing.T, g *webauth.Grant, fleet bool) {
			t.Helper()
			pattern := "/api/v1/jobs/{lease}" + suffix
			target := func(l string) string { return "/api/v1/jobs/" + l + suffix }
			if code, body := get(t, c.api, g, pattern, target(c.kept)); code != http.StatusOK {
				t.Errorf("%s of the later holder's job = %d %s; want 200", pattern, code, body)
			}
			if code, _ := get(t, c.api, g, pattern, target(c.old)); code != http.StatusNotFound {
				t.Errorf("%s of the earlier holder's job = %d; want 404", pattern, code)
			}
			code, _ := get(t, c.api, g, pattern, target(c.unproved))
			if want := map[bool]int{true: unprovedToFleet, false: http.StatusNotFound}[fleet]; code != want {
				t.Errorf("%s of a job not proved = %d to a fleet viewer %v; want %d", pattern, code, fleet, want)
			}
		}
	}
	one := func(suffix string) func(t *testing.T, g *webauth.Grant, fleet bool) {
		return oneAnswering(suffix, http.StatusOK)
	}
	// many is a route answering many: the kept job's tier is named, the others' never.
	many := func(pattern, target string) func(t *testing.T, g *webauth.Grant, fleet bool) {
		return func(t *testing.T, g *webauth.Grant, fleet bool) {
			t.Helper()
			code, body := get(t, c.api, g, pattern, target)
			if code != http.StatusOK {
				t.Fatalf("%s = %d %s", target, code, body)
			}
			if strings.Contains(string(body), "leak-old") {
				t.Errorf("%s names the earlier holder's job: %s", target, body)
			}
			if !fleet && strings.Contains(string(body), "leak-unproved") {
				t.Errorf("%s names a job not proved to a reader who does not see the fleet: %s", target, body)
			}
		}
	}
	// shows is many where the kept job must be named.
	shows := func(pattern, target string) func(t *testing.T, g *webauth.Grant, fleet bool) {
		return func(t *testing.T, g *webauth.Grant, fleet bool) {
			t.Helper()
			many(pattern, target)(t, g, fleet)
			if _, body := get(t, c.api, g, pattern, target); !strings.Contains(string(body), "kept-new") {
				t.Errorf("%s does not name the later holder's job: %s", target, body)
			}
		}
	}

	// total is a route answering a count of jobs at path in its answer: the later holder's one, and to
	// the fleet the job not proved too.
	total := func(target string, path ...string) func(t *testing.T, g *webauth.Grant, fleet bool) {
		return func(t *testing.T, g *webauth.Grant, fleet bool) {
			t.Helper()
			code, body := get(t, c.api, g, target, target)
			var doc any
			if code != http.StatusOK || json.Unmarshal(body, &doc) != nil {
				t.Fatalf("%s = %d %s", target, code, body)
			}
			for _, p := range path {
				m, ok := doc.(map[string]any)
				if !ok {
					t.Fatalf("%s has no %s: %s", target, p, body)
				}
				doc = m[p]
			}
			want := map[bool]float64{false: 1, true: 2}[fleet]
			if got, ok := doc.(float64); !ok || got != want {
				t.Errorf("%s counts %v jobs to a fleet viewer %v; want %v", target, doc, fleet, want)
			}
		}
	}
	// leases is a route answering many jobs by their leases: exactly the later holder's, and to the fleet
	// the job not proved too.
	leases := func(pattern, target string) func(t *testing.T, g *webauth.Grant, fleet bool) {
		return func(t *testing.T, g *webauth.Grant, fleet bool) {
			t.Helper()
			code, body := get(t, c.api, g, pattern, target)
			if code != http.StatusOK {
				t.Fatalf("%s = %d %s", target, code, body)
			}
			for l, want := range map[string]bool{c.kept: true, c.old: false, c.unproved: fleet} {
				if got := strings.Contains(string(body), l); got != want {
					t.Errorf("%s names %s %v to a fleet viewer %v; want %v: %s", target, l, got, fleet, want, body)
				}
			}
		}
	}

	routes := map[string]func(t *testing.T, g *webauth.Grant, fleet bool){
		"GET /api/v1/jobs":               shows("/api/v1/jobs", "/api/v1/jobs"),
		"GET /api/v1/jobs/stats":         shows("/api/v1/jobs/stats", "/api/v1/jobs/stats"),
		"GET /api/v1/jobs/trends":        total("/api/v1/jobs/trends", "total", "jobs"),
		"GET /api/v1/jobs/energy":        many("/api/v1/jobs/energy", "/api/v1/jobs/energy"),
		"GET /api/v1/jobs/caches":        total("/api/v1/jobs/caches", "jobs"),
		"GET /api/v1/jobs/rightsize":     shows("/api/v1/jobs/rightsize", "/api/v1/jobs/rightsize"),
		"GET /api/v1/logs/search":        leases("/api/v1/logs/search", "/api/v1/logs/search?q=needle"),
		"GET /api/v1/alerts":             leases("/api/v1/alerts", "/api/v1/alerts"),
		"GET /api/v1/jobs/{lease}":       one(""),
		"GET /api/v1/jobs/{lease}/usage": one("/usage"),
		"GET /api/v1/jobs/{lease}/logs":  one("/logs"),
		// A TERMINAL ONLY ON A JOB PROVED BY ITS IDS: one not proved is could-not-tell to the fleet.
		"GET /api/v1/jobs/{lease}/terminal": oneAnswering("/terminal", http.StatusServiceUnavailable),
		"GET /api/v1/jobs/{lease}/logs/lines": func(t *testing.T, g *webauth.Grant, fleet bool) {
			t.Helper()
			for _, tc := range []struct {
				lease string
				shown bool
			}{{c.kept, true}, {c.old, false}, {c.unproved, fleet}} {
				code, _ := get(t, c.api, g, "/api/v1/jobs/{lease}/logs/lines",
					"/api/v1/jobs/"+tc.lease+"/logs/lines?first=0&last=0")
				if want := map[bool]int{true: http.StatusOK, false: http.StatusNotFound}[tc.shown]; code != want {
					t.Errorf("lines of %s = %d; want %d", tc.lease, code, want)
				}
			}
		},
		"GET /api/v1/jobs/counts": func(t *testing.T, g *webauth.Grant, fleet bool) {
			t.Helper()
			code, body := get(t, c.api, g, "/api/v1/jobs/counts", "/api/v1/jobs/counts")
			var counts api.JobCounts
			if code != http.StatusOK || json.Unmarshal(body, &counts) != nil {
				t.Fatalf("counts = %d %s", code, body)
			}
			var jobs int64
			for _, s := range counts.States {
				jobs += s.Jobs
			}
			if want := map[bool]int64{false: 1, true: 2}[fleet]; jobs != want {
				t.Errorf("counted %d jobs to a fleet viewer %v; want %d: the later holder's, and to the fleet the "+
					"job not proved", jobs, fleet, want)
			}
		},
		"GET /api/v1/runs/{run}": func(t *testing.T, g *webauth.Grant, fleet bool) {
			t.Helper()
			for _, tc := range []struct {
				run   int64
				shown bool
			}{{c.keptRun, true}, {c.oldRun, false}, {c.unprovedRun, fleet}} {
				code, _ := get(t, c.api, g, "/api/v1/runs/{run}",
					"/api/v1/runs/"+strconv.FormatInt(tc.run, 10)+"?repository=acme/api")
				if (code == http.StatusOK) != tc.shown {
					t.Errorf("run %d = %d; want shown %v", tc.run, code, tc.shown)
				}
			}
		},
	}

	// EVERY ROUTE OF A JOB'S HISTORY IS IN THE TABLE.
	for _, r := range api.Routes() {
		key := r.Method + " " + r.Pattern
		history := strings.HasPrefix(r.Pattern, "/api/v1/jobs") || strings.HasPrefix(r.Pattern, "/api/v1/runs/") ||
			r.Pattern == "/api/v1/alerts" || strings.HasPrefix(r.Pattern, "/api/v1/logs/")
		if _, listed := routes[key]; history && !listed {
			t.Errorf("%s reads a job's history and is not in this table", key)
		}
	}

	for name, check := range routes {
		for _, fleet := range []bool{false, true} {
			check(t, laterHolder(t, fleet), fleet)
			if t.Failed() {
				t.Logf("after %s, fleet %v", name, fleet)
			}
		}
	}
}

// A PERSON'S OWN JOBS ARE READ BY THE GRANT'S IDS (#519): a window whose shared read was cut is read
// again for the grant alone, by GitHub's id for its repository, so a repository renamed since its jobs
// ran is read whole; and by name not at all for a reader who is never shown a job not proved, so no
// such job takes a place under the bound.
func TestAPersonsOwnJobsAreReadByTheGrantsIDs(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{partial: true}
	code, body := get(t, newAPI(t, jobs), laterHolder(t, false), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	jobs.mu.Lock()
	defer jobs.mu.Unlock()
	if len(jobs.readScopes) == 0 {
		t.Fatal("a cut window was not read again for the grant")
	}
	got := jobs.readScopes[0]
	if len(got.RepositoryIDs) != 1 || got.RepositoryIDs[0] != 222 || len(got.Repos) != 0 || len(got.Owners) != 0 {
		t.Errorf("the grant's own read asked for %+v; want acme/api by GitHub's id 222 alone", got)
	}
}

// AN ORGANISATION'S OWNER SEES A JOB NOT PROVED ONLY OF THE ORGANISATIONS THEY OWN (#519): owning acme
// makes them see the fleet, and a job not proved recorded under acme's name is shown them, but one
// recorded under globex's, which they may read by name, is not, since GitHub may have given that name
// away.
func TestAnOwnersFleetSightAdmitsUnprovedJobsOfTheirOrganisationsAlone(t *testing.T) {
	t.Parallel()

	acme, globex := lease(201), lease(202)
	jobs := &fakeJobs{records: map[string]jobrecord.Record{}}
	for l, repo := range map[string]string{acme: "acme/x", globex: "globex/tool"} {
		rec := jobrecord.Build(jobrecord.Parts{Job: alloc.JobRecord{LeaseID: l, Tier: "small", Repo: repo}})
		rec.Admission = unproved(repo)
		jobs.records[l] = rec
	}
	a, err := api.New(jobs, nil, nil, nil, func() time.Time { return now },
		api.WithFleet(&fakeFleet{}, func(int64) bool { return false }, true))
	if err != nil {
		t.Fatal(err)
	}
	g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "octocat", SubjectID: "9", SessionID: lease(991)},
		testScope(nil, []string{"acme/x", "globex/tool"}), now.Add(time.Hour))
	t.Cleanup(g.End)
	g.SetOrgAdmin(webauth.OrgAdmin{Of: []string{"acme"}, Asked: true, Known: true})

	if code, body := get(t, a, g, "/api/v1/jobs/{lease}", "/api/v1/jobs/"+acme); code != http.StatusOK {
		t.Errorf("acme's job not proved, to acme's owner = %d %s; want it shown", code, body)
	}
	if code, _ := get(t, a, g, "/api/v1/jobs/{lease}", "/api/v1/jobs/"+globex); code != http.StatusNotFound {
		t.Errorf("globex's job not proved, to acme's owner = %d; want 404", code)
	}
}

// A RUN RECORDED UNDER THE NAME ITS REPOSITORY HAD BEFORE A RENAME IS ITS RUN (#519): asked for by the
// repository's name now, its rows recorded under the old name and proved by the same id are its jobs.
func TestARunRecordedUnderARepositorysOldNameIsItsRun(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{rows: []alloc.JobSummary{{LeaseID: lease(301), Tier: "small", Repo: "acme/old",
		Admission:   alloc.JobRepository{Name: "acme/old", IDs: alloc.RepositoryIDs{RepositoryID: 222, OwnerID: 10}},
		GitHubRunID: 41, RunAttempt: 1, QueuedAt: stamp(now.Add(-time.Hour)), StartedAt: stamp(now.Add(-time.Hour))}}}
	code, body := get(t, newAPI(t, jobs), laterHolder(t, false), "/api/v1/runs/{run}", "/api/v1/runs/41?repository=acme/api")
	if code != http.StatusOK || !strings.Contains(string(body), lease(301)) {
		t.Errorf("a run recorded under the repository's old name = %d %s; want its job", code, body)
	}
}

// THE ALERTS SHOW A NOTICE ONLY OF A JOB ITS READER IS ADMITTED TO (#519), whatever the source answered:
// a notice of another repository's job is not shown, by the ids it carries.
func TestTheAlertsShowANoticeOnlyOfAJobItsReaderIsAdmittedTo(t *testing.T) {
	t.Parallel()

	al := &fakeAlerts{notices: []api.AlertNoticeSource{
		{Rule: "deploys", Lease: lease(401), Condition: "failed", State: alloc.AlertNoticeDelivered, Repository: "acme/api", CreatedAt: now},
		{Rule: "deploys", Lease: lease(402), Condition: "failed", State: alloc.AlertNoticeDelivered, Repository: "acme/api", CreatedAt: now,
			Admission: alloc.JobRepository{Name: "acme/api", IDs: alloc.RepositoryIDs{RepositoryID: 999, OwnerID: 10}}},
	}}
	code, body := get(t, alertsAPI(t, al), grantFor(t, "acme/api"), "/api/v1/alerts", "/api/v1/alerts")
	if code != http.StatusOK || !strings.Contains(string(body), lease(401)) || strings.Contains(string(body), lease(402)) {
		t.Errorf("alerts = %d %s; want the notice of acme/api's job alone, not one another repository held "+
			"the name for", code, body)
	}
}

// A GRANT THAT ENDS WHILE A JOB'S RECORD OR USAGE IS READ RELEASES NONE OF IT (#519): each is admitted
// once more once encoded, before a byte is written.
func TestAGrantEndedWhileARecordIsReadReleasesNoneOfIt(t *testing.T) {
	t.Parallel()

	ids := idsOf("acme/api")
	rec := jobrecord.Build(jobrecord.Parts{Job: alloc.JobRecord{LeaseID: lease(501), Tier: "small", Repo: "acme/api",
		GitHubRunID: 7, RepositoryID: ids.RepositoryID, OwnerID: ids.OwnerID, RepositoryRunID: 7}})
	for _, route := range []string{"/api/v1/jobs/{lease}", "/api/v1/jobs/{lease}/usage"} {
		g := grantFor(t, "acme/api")
		jobs := &fakeJobs{records: map[string]jobrecord.Record{lease(501): rec},
			seriesRepo: map[string]string{lease(501): "acme/api"}, onRecordRead: g.End}
		target := strings.Replace(route, "{lease}", lease(501), 1)
		if code, body := get(t, newAPI(t, jobs), g, route, target); code != http.StatusNotFound {
			t.Errorf("%s whose grant ended while it was read = %d %s; want 404", route, code, body)
		}
		still := grantFor(t, "acme/api")
		held := &fakeJobs{records: map[string]jobrecord.Record{lease(501): rec},
			seriesRepo: map[string]string{lease(501): "acme/api"}}
		if code, body := get(t, newAPI(t, held), still, route, target); code != http.StatusOK {
			t.Errorf("%s whose grant held = %d %s; want it shown", route, code, body)
		}
	}
}

// A RUN'S PAGE ASKED BY ONE REPOSITORY'S ID IS NOT ANOTHER'S RUN (#519): a reader who sees both
// repositories that held acme/api asks for acme/api, GitHub's 222, and a proved run of 111 recorded under
// the name is not shown as 222's.
func TestARunsPageAskedByOneRepositorysIDIsNotAnothersRun(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{rows: []alloc.JobSummary{{LeaseID: lease(302), Tier: "small", Repo: "acme/api",
		Admission:   alloc.JobRepository{Name: "acme/api", IDs: alloc.RepositoryIDs{RepositoryID: 111, OwnerID: 10}},
		GitHubRunID: 42, RunAttempt: 1, QueuedAt: stamp(now.Add(-time.Hour)), StartedAt: stamp(now.Add(-time.Hour))}}}
	g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "octocat", SubjectID: "9", SessionID: lease(992)},
		webauth.NewScopeOf(nil, []webauth.Repository{{Name: "acme/api", ID: 222, OwnerID: 10},
			{Name: "acme/old", ID: 111, OwnerID: 10}}), now.Add(time.Hour))
	t.Cleanup(g.End)
	if code, body := get(t, newAPI(t, jobs), g, "/api/v1/runs/{run}", "/api/v1/runs/42?repository=acme/api"); code !=
		http.StatusNotFound {
		t.Errorf("another repository's run under the asked name = %d %s; want 404", code, body)
	}
}

// A JOB ADMITTED BY ITS NAME IS ADMITTED BY ITS ROW AS IT IS ONCE ENCODED (#519): a fleet viewer reads a
// job not proved, and once its record is read the ledger proves it another repository's, which the
// viewer's grant does not hold, so nothing of it is released.
func TestAJobAdmittedByNameIsAdmittedByItsRowOnceEncoded(t *testing.T) {
	t.Parallel()

	rec := jobrecord.Build(jobrecord.Parts{Job: alloc.JobRecord{LeaseID: lease(601), Tier: "small", Repo: "acme/api"}})
	rec.Admission = unproved("acme/api")
	// PROVED, ONCE IT WAS READ, TO A REPOSITORY THAT ONCE HELD THE NAME.
	jobs := &fakeJobs{records: map[string]jobrecord.Record{lease(601): rec},
		admissionNow: map[string]alloc.JobRepository{lease(601): {Name: "acme/api",
			IDs: alloc.RepositoryIDs{RepositoryID: 111, OwnerID: 10}}}}
	a, err := api.New(jobs, nil, nil, nil, func() time.Time { return now },
		api.WithFleet(&fakeFleet{}, func(id int64) bool { return id == 77 }, false))
	if err != nil {
		t.Fatal(err)
	}
	if code, body := get(t, a, laterHolder(t, true), "/api/v1/jobs/{lease}", "/api/v1/jobs/"+lease(601)); code !=
		http.StatusNotFound {
		t.Errorf("a job proved another repository's while it was read = %d %s; want 404", code, body)
	}
}

// A READ A REVOCATION CANCELLED IS OF A JOB THAT NO LONGER EXISTS TO ITS READER (#519): 404, never
// could-not-tell; a read that failed with the grant still holding is 503.
func TestAReadARevocationCancelledIsAJobThatDoesNotExist(t *testing.T) {
	t.Parallel()

	ended := grantFor(t, "acme/api")
	jobs := &fakeJobs{err: errors.New("context canceled"), onRecordRead: ended.End}
	if code, _ := get(t, newAPI(t, jobs), ended, "/api/v1/jobs/{lease}", "/api/v1/jobs/"+lease(602)); code !=
		http.StatusNotFound {
		t.Errorf("a read its grant's end cancelled = %d; want 404", code)
	}
	if code, _ := get(t, newAPI(t, &fakeJobs{err: errors.New("disk on fire")}), grantFor(t, "acme/api"),
		"/api/v1/jobs/{lease}", "/api/v1/jobs/"+lease(602)); code != http.StatusServiceUnavailable {
		t.Errorf("a read that failed with the grant holding = %d; want 503", code)
	}
}

// COULD-NOT-TELL IS NEVER A JOB THAT DOES NOT EXIST (#519): an owner's organisations GitHub did not wholly
// answer, for a job not proved, and a name the grant holds without GitHub's ids, for a proved one, each
// answer 503; a job the answers that did come refuse is 404.
func TestWhetherAJobMayBeSeenCouldNotTellIsNotANo(t *testing.T) {
	t.Parallel()

	acme, globex, proved, initech := lease(211), lease(212), lease(213), lease(214)
	jobs := &fakeJobs{records: map[string]jobrecord.Record{}}
	for l, repo := range map[string]string{acme: "acme/x", globex: "globex/tool", initech: "initech/app"} {
		rec := jobrecord.Build(jobrecord.Parts{Job: alloc.JobRecord{LeaseID: l, Tier: "small", Repo: repo}})
		rec.Admission = unproved(repo)
		jobs.records[l] = rec
	}
	jobs.records[proved] = jobrecord.Build(jobrecord.Parts{Job: alloc.JobRecord{LeaseID: proved, Tier: "small",
		Repo: "acme/api"}})
	rec := jobs.records[proved]
	rec.Admission = provedJob("acme/api")
	jobs.records[proved] = rec
	a, err := api.New(jobs, nil, nil, nil, func() time.Time { return now },
		api.WithFleet(&fakeFleet{}, func(int64) bool { return false }, true))
	if err != nil {
		t.Fatal(err)
	}
	grant := func(scope webauth.Scope, admin webauth.OrgAdmin) *webauth.Grant {
		g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
			Subject: "octocat", SubjectID: "9", SessionID: lease(992)}, scope, now.Add(time.Hour))
		t.Cleanup(g.End)
		g.SetOrgAdmin(admin)

		return g
	}

	unsure := grant(testScope(nil, []string{"acme/x", "globex/tool", "initech/app"}),
		webauth.OrgAdmin{Of: []string{"acme"}, Asked: true, Known: false, Unknown: []string{"globex"}})
	// INITECH ANSWERED, A MEMBER: its job is refused beside globex's that could not be told.
	if code, body := get(t, a, unsure, "/api/v1/jobs/{lease}", "/api/v1/jobs/"+initech); code != http.StatusNotFound {
		t.Errorf("initech's job, initech answered and not owned, another answer missing = %d %s; want 404", code, body)
	}
	if code, body := get(t, a, unsure, "/api/v1/jobs/{lease}", "/api/v1/jobs/"+acme); code != http.StatusOK {
		t.Errorf("acme's job to acme's owner, another answer missing = %d %s; want 200", code, body)
	}
	if code, body := get(t, a, unsure, "/api/v1/jobs/{lease}", "/api/v1/jobs/"+globex); code != http.StatusServiceUnavailable {
		t.Errorf("globex's job with globex's answer missing = %d %s; want 503", code, body)
	}

	sure := grant(testScope(nil, []string{"acme/x", "globex/tool"}),
		webauth.OrgAdmin{Of: []string{"acme"}, Asked: true, Known: true})
	if code, body := get(t, a, sure, "/api/v1/jobs/{lease}", "/api/v1/jobs/"+globex); code != http.StatusNotFound {
		t.Errorf("globex's job to acme's owner, every answer in = %d %s; want 404", code, body)
	}

	unresolved := grant(webauth.NewScope(nil, []string{"acme/api"}), webauth.OrgAdmin{})
	if code, body := get(t, a, unresolved, "/api/v1/jobs/{lease}", "/api/v1/jobs/"+proved); code != http.StatusServiceUnavailable {
		t.Errorf("a proved job of a name the grant holds without ids = %d %s; want 503", code, body)
	}
	other := grant(testScope(nil, []string{"acme/other"}), webauth.OrgAdmin{})
	if code, body := get(t, a, other, "/api/v1/jobs/{lease}", "/api/v1/jobs/"+proved); code != http.StatusNotFound {
		t.Errorf("a proved job of another repository = %d %s; want 404", code, body)
	}
}

// AN ENDED GRANT'S JOB IS ONE THAT DOES NOT EXIST, WHATEVER IT COULD NOT TELL (#519): a proved job of a name
// the grant holds without ids, its grant ended while the job was read, answers 404, not 503.
func TestAnEndedGrantsJobIsOneThatDoesNotExist(t *testing.T) {
	t.Parallel()

	rec := jobrecord.Build(jobrecord.Parts{Job: alloc.JobRecord{LeaseID: lease(215), Tier: "small", Repo: "acme/api"}})
	rec.Admission = provedJob("acme/api")
	jobs := &fakeJobs{records: map[string]jobrecord.Record{lease(215): rec}}
	a, err := api.New(jobs, nil, nil, nil, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "octocat", SessionID: lease(995)}, webauth.NewScope(nil, []string{"acme/api"}), now.Add(time.Hour))
	t.Cleanup(g.End)

	if code, body := get(t, a, g, "/api/v1/jobs/{lease}", "/api/v1/jobs/"+lease(215)); code != http.StatusServiceUnavailable {
		t.Fatalf("a name held without ids, its grant holding = %d %s; want 503", code, body)
	}
	jobs.onRecordRead = g.End
	if code, body := get(t, a, g, "/api/v1/jobs/{lease}", "/api/v1/jobs/"+lease(215)); code != http.StatusNotFound {
		t.Errorf("the same, its grant ended while the job was read = %d %s; want 404", code, body)
	}
}

// A RUN OF A REPOSITORY IT COULD NOT TELL OF IS COULD-NOT-TELL (#519): asked by a name the grant holds
// without GitHub's ids, a run nothing of which is admitted answers 503; asked by a name it holds with
// them, 404.
func TestARunOfARepositoryItCouldNotTellOfIsCouldNotTell(t *testing.T) {
	t.Parallel()

	rows := []alloc.JobSummary{{LeaseID: lease(216), Repo: "acme/api", Tier: "small", GitHubRunID: 4242, StartedAt: "2026-12-12T10:00:00Z",
		Admission: provedJob("acme/api")}}
	a, err := api.New(&fakeJobs{rows: rows}, nil, nil, nil, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	grant := func(scope webauth.Scope) *webauth.Grant {
		g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
			Subject: "octocat", SessionID: lease(996)}, scope, now.Add(time.Hour))
		t.Cleanup(g.End)

		return g
	}
	target := "/api/v1/runs/4242?repository=acme/api"
	if code, body := get(t, a, grant(webauth.NewScope(nil, []string{"acme/api"})), "/api/v1/runs/{run}", target); code != http.StatusServiceUnavailable {
		t.Errorf("a run of a name held without ids = %d %s; want 503", code, body)
	}
	if code, body := get(t, a, grant(testScope(nil, []string{"acme/other"})), "/api/v1/runs/{run}",
		"/api/v1/runs/4242?repository=acme/other"); code != http.StatusNotFound {
		t.Errorf("a run asked by another repository the grant holds with its ids = %d %s; want 404", code, body)
	}
}
