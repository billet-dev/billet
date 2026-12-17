package api_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apischema"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/guestreport"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/openapi"
	"github.com/billet-dev/billet/internal/webauth"
)

// now is the tests' clock, on the wall's, so a grant's real deadline lies ahead.
var now = time.Now().UTC().Truncate(time.Second)

// stamp is a time as the ledger writes it.
func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z07:00") }

// fakeJobs is the ledger as the API reads it: rows in memory, listed as
// ListJobs lists them, and records by lease.
type fakeJobs struct {
	// runReads counts RunJobs' reads, runLimit is the limit the last one asked, and onRunRead
	// runs as one returns.
	runReads  int
	runLimit  int
	onRunRead func()
	// onRecordRead runs as a record is read.
	onRecordRead func()
	mu           sync.Mutex
	rows         []alloc.JobSummary
	records      map[string]jobrecord.Record
	err          error
	// read counts the records read past their admission, listed the pages read.
	read, listed int
	// facts are the jobs Facts answers, partial whether it says the window held more,
	// factsErr its failure, and windows every window it was asked for.
	facts    []alloc.JobFact
	partial  bool
	factsErr error
	windows  [][2]time.Time
	// earliest is the earliest start EarliestStart answers, none when zero, and earliestErr
	// its error; earliestReads counts its reads.
	earliest      time.Time
	earliestErr   error
	earliestReads int
	earliestGate  chan struct{}
	// earliestPanics makes EarliestStart panic; windowsBy answers Facts by a window's end.
	earliestPanics bool
	windowsBy      map[time.Time]fakeWindow
	// gate, when set, holds every Facts until it is closed; panics makes Facts panic.
	gate   chan struct{}
	panics bool
	// counts are the groups Counts answers, countsPartial whether it says the window held
	// more, countsErr its failure, countsPanics whether it panics, and countWindows every
	// window it was asked for.
	counts        []alloc.JobStateCount
	countsPartial bool
	countsErr     error
	countsPanics  bool
	countWindows  [][2]time.Time
	// series are the series Series answers by lease, each of the repository
	// seriesRepo names, seriesErr its failure, and seriesRead how many were read past
	// their admission.
	series     map[string]jobrecord.Series
	seriesRepo map[string]string
	seriesErr  error
	seriesRead int
	// scopedPartial and scopedCountsPartial are what the scoped reads say of the caller's own
	// jobs, scopedErr the scoped facts' failure, and scopesAsked every scope they were asked for.
	scopedPartial       bool
	scopedCountsPartial bool
	scopedErr           error
	scopesAsked         [][]string
	// scopedExtra are jobs the scoped read finds that the shared read left out: the caller's
	// older jobs a cut dropped.
	scopedExtra []alloc.JobFact
	// readScopes is every scope the scoped reads were asked for, whole.
	readScopes []alloc.ReadScope
	// admissionNow is what a lease's job is admitted by once it was read, where a test sets it:
	// its row as it is now; admissionFrom, where set, answers a lease no other field holds.
	admissionNow  map[string]alloc.JobRepository
	admissionFrom func(lease string) (alloc.JobRepository, bool)
	// seriesAdmission is what a lease's series is admitted by, where a test sets it, else
	// provedJob of its seriesRepo.
	seriesAdmission map[string]alloc.JobRepository
}

func (f *fakeJobs) Series(_ context.Context, lease string, admit func(alloc.JobRepository) bool) (jobrecord.Series,
	error,
) {
	f.mu.Lock()
	defer f.mu.Unlock()

	repo, ok := f.seriesRepo[lease]
	switch {
	case f.seriesErr != nil:
		return jobrecord.Series{}, f.seriesErr
	case !ok:
		return jobrecord.Series{}, alloc.ErrLeaseNotFound
	case !admit(f.seriesAdmissionOf(lease, repo)):
		return jobrecord.Series{}, jobrecord.ErrNotAdmitted
	}
	if f.onRecordRead != nil {
		f.onRecordRead()
	}
	f.seriesRead++
	s := f.series[lease]
	s.Admission = f.seriesAdmissionOf(lease, repo)

	return s, nil
}

func (f *fakeJobs) Counts(_ context.Context, from, until time.Time) ([]alloc.JobStateCount, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.countWindows = append(f.countWindows, [2]time.Time{from, until})
	if f.countsPanics {
		panic("a count that panicked")
	}
	if f.countsErr != nil {
		return nil, false, f.countsErr
	}

	return provedCounts(slices.Clone(f.counts)), f.countsPartial, nil
}

func (f *fakeJobs) countReads() [][2]time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.countWindows)
}

func (f *fakeJobs) Facts(ctx context.Context, from, until time.Time) ([]alloc.JobFact, bool, error) {
	f.mu.Lock()
	f.windows = append(f.windows, [2]time.Time{from, until})
	gate, panics := f.gate, f.panics
	f.mu.Unlock()

	// A READ ENDS WITH ITS CONTEXT, as the ledger's does.
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	if panics {
		panic("a read that panicked")
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if w, ok := f.windowsBy[until.UTC()]; ok {
		return provedFacts(slices.Clone(w.facts)), w.partial, w.err
	}
	if f.factsErr != nil {
		return nil, false, f.factsErr
	}

	return provedFacts(slices.Clone(f.facts)), f.partial, nil
}

// inReadScope says the scoped reads find a job of repo: by GitHub's ids it is admitted by (its own, or
// idsOf its repository where its test set none), or by its name.
func inReadScope(admission alloc.JobRepository, repo string, scope alloc.ReadScope) bool {
	ids := admission.IDs
	if admission == (alloc.JobRepository{}) {
		ids = idsOf(repo)
	}
	if ids.RepositoryID > 0 && (slices.Contains(scope.RepositoryIDs, ids.RepositoryID) ||
		slices.Contains(scope.OwnerIDs, ids.OwnerID)) {
		return true
	}

	return inScope(repo, scope.Owners, scope.Repos)
}

// inScope says repo is one of owners' or one of repos, without case, as the scoped reads ask.
func inScope(repo string, owners, repos []string) bool {
	owner, _, _ := strings.Cut(repo, "/")
	for _, o := range owners {
		if strings.EqualFold(o, owner) {
			return true
		}
	}
	for _, r := range repos {
		if strings.EqualFold(r, repo) {
			return true
		}
	}

	return false
}

// ScopedFacts answers the jobs of the window Facts would answer that are in the scope asked,
// with scopedPartial, and records the scope.
func (f *fakeJobs) ScopedFacts(_ context.Context, from, until time.Time, scope alloc.ReadScope,
) ([]alloc.JobFact, bool, error) {
	owners, repos := scope.Owners, scope.Repos
	f.mu.Lock()
	f.readScopes = append(f.readScopes, scope)
	f.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()

	f.scopesAsked = append(f.scopesAsked, append(append([]string{}, owners...), repos...))
	if f.scopedErr != nil {
		return nil, false, f.scopedErr
	}
	facts := append(slices.Clone(f.facts), f.scopedExtra...)
	if w, ok := f.windowsBy[until.UTC()]; ok {
		facts = w.facts
	}
	var out []alloc.JobFact
	for i := range facts {
		if inReadScope(facts[i].Admission, facts[i].Repo, scope) {
			out = append(out, facts[i])
		}
	}

	return provedFacts(out), f.scopedPartial, nil
}

// ScopedCounts answers the counts in the scope asked, with scopedCountsPartial.
func (f *fakeJobs) ScopedCounts(_ context.Context, from, until time.Time, scope alloc.ReadScope,
) ([]alloc.JobStateCount, bool, error) {
	owners, repos := scope.Owners, scope.Repos
	f.mu.Lock()
	defer f.mu.Unlock()

	f.scopesAsked = append(f.scopesAsked, append(append([]string{}, owners...), repos...))
	var out []alloc.JobStateCount
	for _, c := range f.counts {
		if inReadScope(c.Admission, c.Repo, scope) {
			out = append(out, c)
		}
	}

	return provedCounts(out), f.scopedCountsPartial, nil
}

// fakeWindow is what Facts answers for one window, by its end, in place of facts, partial and
// factsErr.
type fakeWindow struct {
	facts   []alloc.JobFact
	partial bool
	err     error
}

func (f *fakeJobs) EarliestStart(ctx context.Context) (time.Time, bool, error) {
	f.mu.Lock()
	// COUNTED AS IT IS ASKED, so a read cancelled at the gate is counted too.
	f.earliestReads++
	gate, panics := f.earliestGate, f.earliestPanics
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return time.Time{}, false, ctx.Err()
		}
	}
	if panics {
		panic("an earliest start that panicked")
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.earliestErr != nil {
		return time.Time{}, false, f.earliestErr
	}

	return f.earliest, !f.earliest.IsZero(), nil
}

func (f *fakeJobs) earliestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.earliestReads
}

func (f *fakeJobs) factReads() [][2]time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.windows)
}

func (f *fakeJobs) List(_ context.Context, flt alloc.JobFilter, after alloc.JobCursor, limit int,
) ([]alloc.JobSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listed++
	if f.err != nil {
		return nil, f.err
	}

	rows := slices.Clone(f.rows)
	slices.SortFunc(rows, func(a, b alloc.JobSummary) int {
		if c := strings.Compare(b.QueuedAt, a.QueuedAt); c != 0 {
			return c
		}

		return strings.Compare(b.LeaseID, a.LeaseID)
	})

	var out []alloc.JobSummary
	for i := range rows {
		r := &rows[i]
		switch {
		case r.QueuedAt < stamp(flt.Since) || r.QueuedAt >= stamp(flt.Until):
		case flt.Tier != "" && r.Tier != flt.Tier:
		case !after.Zero() && (r.QueuedAt > after.QueuedAt || (r.QueuedAt == after.QueuedAt && r.LeaseID >= after.LeaseID)):
		default:
			out = append(out, *r)
		}
		if len(out) == limit {
			break
		}
	}

	return provedRows(out), nil
}

// RunJobs is at most limit of the rows whose run is run, oldest assignment first,
// every repository's.
func (f *fakeJobs) RunJobs(_ context.Context, run int64, limit int) ([]alloc.JobSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runReads++
	f.runLimit = limit
	if f.onRunRead != nil {
		f.onRunRead()
	}
	if f.err != nil {
		return nil, f.err
	}

	var out []alloc.JobSummary
	// AS THE QUERY READS: the run's jobs that started, every repository's.
	for i := range f.rows {
		if f.rows[i].GitHubRunID == run && f.rows[i].StartedAt != "" {
			out = append(out, f.rows[i])
		}
	}
	slices.SortStableFunc(out, func(a, b alloc.JobSummary) int { return strings.Compare(a.QueuedAt, b.QueuedAt) })

	return provedRows(out[:min(len(out), limit)]), nil
}

// Record admits the job on its repository before counting it read, as
// jobrecord.Read reads nothing past the job's own row for one it refuses.
func (f *fakeJobs) Record(_ context.Context, lease string, admit func(alloc.JobRepository) bool) (jobrecord.Record,
	error,
) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.onRecordRead != nil {
		f.onRecordRead()
	}
	r, ok := f.records[lease]
	switch {
	case f.err != nil:
		return jobrecord.Record{}, f.err
	case !ok:
		return jobrecord.Record{}, alloc.ErrLeaseNotFound
	}
	// THE FAKE'S RECORDS ARE PROVED BY idsOf THEIR NAME, unless a test set what one is admitted by.
	if r.Admission == (alloc.JobRepository{}) {
		r.Admission = provedJob(r.Repository)
	}
	if admit != nil && !admit(r.Admission) {
		return jobrecord.Record{}, jobrecord.ErrNotAdmitted
	}
	f.read++

	return r, nil
}

// seriesAdmissionOf is what a lease's series is admitted by.
func (f *fakeJobs) seriesAdmissionOf(lease, repo string) alloc.JobRepository {
	if a, ok := f.seriesAdmission[lease]; ok {
		return a
	}

	return provedJob(repo)
}

// Admission is what a lease's job is admitted by now: its record's, else its series'.
func (f *fakeJobs) Admission(_ context.Context, lease string) (alloc.JobRepository, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if a, ok := f.admissionNow[lease]; ok {
		return a, nil
	}
	if r, ok := f.records[lease]; ok {
		if r.Admission == (alloc.JobRepository{}) {
			return provedJob(r.Repository), nil
		}

		return r.Admission, nil
	}
	if repo, ok := f.seriesRepo[lease]; ok {
		return f.seriesAdmissionOf(lease, repo), nil
	}
	if f.admissionFrom != nil {
		if a, ok := f.admissionFrom(lease); ok {
			return a, nil
		}
	}

	return alloc.JobRepository{}, alloc.ErrLeaseNotFound
}

func (f *fakeJobs) reads() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.read
}

func (f *fakeJobs) pages() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.listed
}

// lease is the nth lease id.
func lease(n int) string { return fmt.Sprintf("%032x", n) }

// row is a job of repo, assigned minutes before now.
func row(n int, repo string, minutes int) alloc.JobSummary {
	return alloc.JobSummary{LeaseID: lease(n), Tier: "small", Node: "epyc-1", Repo: repo,
		WorkflowRef: repo + "/.github/workflows/ci.yml@refs/heads/main", JobName: "build",
		QueuedAt: stamp(now.Add(-time.Duration(minutes) * time.Minute)), VCPU: 2, Memory: 4 << 30}
}

// grantFor is a GitHub person who sees repos.
func grantFor(t *testing.T, repos ...string) *webauth.Grant {
	t.Helper()

	g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "octocat", SessionID: lease(999)}, testScope(nil, repos), now.Add(time.Hour))
	t.Cleanup(g.End)

	return g
}

var generated = sync.OnceValues(func() ([]byte, error) { return apischema.Generate("../..") })

// schema is the document the API's answers are checked against.
func schema(t *testing.T) []byte {
	t.Helper()

	doc, err := generated()
	if err != nil {
		t.Fatalf("generate the document: %v", err)
	}

	return doc
}

func newAPI(t *testing.T, jobs api.Jobs) *api.API {
	t.Helper()

	a, err := api.New(jobs, nil, nil, nil, func() time.Time { return now })
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}

	return a
}

// get serves one request as the grant, checks the answer against the document,
// and answers it.
func get(t *testing.T, a *api.API, g *webauth.Grant, pattern, target string) (int, []byte) {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
	if g != nil {
		req = req.WithContext(webauth.WithGrant(req.Context(), g))
	}
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)

	body := rec.Body.Bytes()
	if err := openapi.Validate(schema(t), http.MethodGet, pattern, rec.Code, body); err != nil {
		t.Errorf("GET %s answered %d with what the document does not describe: %v\n%s", target, rec.Code, err, body)
	}
	if err := openapi.ValidateHeaders(schema(t), http.MethodGet, pattern, rec.Code, rec.Result().Header); err != nil {
		t.Errorf("GET %s: %v", target, err)
	}

	return rec.Code, body
}

func codeOf(t *testing.T, body []byte) apiwire.ErrorCode {
	t.Helper()

	var e api.ErrorResponse
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("not an error body: %s", body)
	}

	return e.Error.Code
}

func leasesOf(t *testing.T, body []byte) ([]string, string) {
	t.Helper()

	var l api.JobList
	if err := json.Unmarshal(body, &l); err != nil {
		t.Fatalf("not a job list: %v\n%s", err, body)
	}
	out := make([]string, 0, len(l.Jobs))
	for i := range l.Jobs {
		out = append(out, l.Jobs[i].Lease)
	}

	return out, l.NextCursor
}

// A REQUEST THE EDGE DID NOT AUTHENTICATE IS REFUSED, every route alike, and
// nothing is read for it.
func TestARequestWithNoGrantIsRefused(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{rows: []alloc.JobSummary{row(1, "acme/api", 1)}}
	a := newAPI(t, jobs)
	for _, target := range []string{"/api/v1/session", "/api/v1/jobs", "/api/v1/jobs/" + lease(1), "/api/v1/jobs/stats",
		"/api/v1/jobs/" + lease(1) + "/logs", "/api/v1/jobs/" + lease(1) + "/logs/lines?first=0&last=0",
		"/api/v1/alerts"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with no grant: %d", target, rec.Code)
		}
	}
	if jobs.pages()+jobs.reads() != 0 {
		t.Errorf("an unauthenticated request read the ledger %d times", jobs.pages()+jobs.reads())
	}
}

// THE SESSION ROUTE SAYS WHO AND WHAT THEY SEE.
func TestTheSessionRouteSaysWhoAndWhat(t *testing.T) {
	t.Parallel()

	code, body := get(t, newAPI(t, &fakeJobs{}), grantFor(t, "Acme/API", "acme/web"), "/api/v1/session",
		"/api/v1/session")
	var s api.SessionResponse
	if err := json.Unmarshal(body, &s); err != nil || code != http.StatusOK {
		t.Fatalf("%d %v %s", code, err, body)
	}
	if s.Subject != "octocat" || s.Kind != "github" || s.SessionID != lease(999) ||
		strings.Join(s.Scope.Repositories, ",") != "acme/api,acme/web" || len(s.Scope.Owners) != 0 ||
		s.ExpiresAt != now.Add(time.Hour).Format(time.RFC3339) {
		t.Errorf("session = %+v", s)
	}
}

// THE SESSION ROUTE NAMES WHAT GITHUB HAS NOT RESOLVED (#1996): a name the grant holds without GitHub's
// ids, an owner whole or a single repository, is listed; one with its ids is not, and a grant of none is
// an empty list, never null.
func TestTheSessionRouteNamesWhatGitHubHasNotResolved(t *testing.T) {
	t.Parallel()

	a := newAPI(t, &fakeJobs{})
	session := func(scope webauth.Scope) api.SessionResponse {
		t.Helper()
		g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindOIDC, Issuer: "https://idp.example",
			Subject: "octocat", SessionID: lease(997)}, scope, now.Add(time.Hour))
		t.Cleanup(g.End)
		code, body := get(t, a, g, "/api/v1/session", "/api/v1/session")
		var s api.SessionResponse
		if err := json.Unmarshal(body, &s); err != nil || code != http.StatusOK {
			t.Fatalf("%d %v %s", code, err, body)
		}
		if !strings.Contains(string(body), `"unresolved":[`) {
			t.Errorf("unresolved is not a list: %s", body)
		}

		return s
	}

	mixed := webauth.NewScopeOf([]webauth.Owner{{Name: "Globex"}, {Name: "acme", ID: 10}},
		[]webauth.Repository{{Name: "acme/api", ID: 501, OwnerID: 10}, {Name: "initech/app"}})
	if got := session(mixed).Scope.Unresolved; strings.Join(got, ",") != "globex,initech/app" {
		t.Errorf("unresolved = %v; want globex and initech/app", got)
	}
	if got := session(testScope(nil, []string{"acme/api"})).Scope.Unresolved; len(got) != 0 {
		t.Errorf("a grant whose every name has its ids: unresolved = %v; want none", got)
	}
}

// THE SESSION ROUTE NAMES THE GITHUB PERSON THE REQUEST COUNTS AS: a GitHub
// person themselves, an issuer's subject by the account it linked, and nobody
// for an unlinked one.
func TestTheSessionRouteNamesTheGitHubPersonItCountsAs(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		p      webauth.Principal
		login  string
		id     int64
		linked bool
	}{
		"a GitHub person": {webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "octocat",
			SubjectID: "1001"}, "octocat", 1001, false},
		"a linked issuer's subject": {webauth.Principal{Kind: webauth.KindOIDC, Issuer: "https://idp.example.com",
			Subject: "u-1", LinkedID: "1001", LinkedLogin: "octocat"}, "octocat", 1001, true},
		"an unlinked issuer's subject": {webauth.Principal{Kind: webauth.KindOIDC,
			Issuer: "https://idp.example.com", Subject: "u-1"}, "", 0, false},
	} {
		g := webauth.NewGrant(t.Context(), tc.p, testScope(nil, []string{"acme/api"}), now.Add(time.Hour))
		t.Cleanup(g.End)

		code, body := get(t, newAPI(t, &fakeJobs{}), g, "/api/v1/session", "/api/v1/session")
		var s api.SessionResponse
		if err := json.Unmarshal(body, &s); err != nil || code != http.StatusOK {
			t.Fatalf("%s: %d %v %s", name, code, err, body)
		}
		if s.GitHubLogin != tc.login || s.GitHubID != tc.id || s.Linked != tc.linked {
			t.Errorf("%s: session = %+v; want GitHub %q (%d), linked %v", name, s, tc.login, tc.id, tc.linked)
		}
	}
}

// A JOB IN THE LIST SAYS THE BRANCH AND THE COMMIT ITS RUN WAS AT, as GitHub records them,
// and nothing where none is recorded.
func TestAJobInTheListSaysItsBranchAndCommit(t *testing.T) {
	t.Parallel()

	at := row(1, "acme/api", 1)
	at.HeadSHA, at.HeadBranch = "4f2a91c", "fix/cart"
	jobs := &fakeJobs{rows: []alloc.JobSummary{at, row(2, "acme/api", 2)}}
	code, body := get(t, newAPI(t, jobs), grantFor(t, "acme/api"), "/api/v1/jobs", "/api/v1/jobs")

	var got api.JobList
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil || len(got.Jobs) != 2 {
		t.Fatalf("%d %s", code, body)
	}
	if got.Jobs[0].HeadSHA != "4f2a91c" || got.Jobs[0].HeadBranch != "fix/cart" || got.Jobs[1].HeadSHA != "" ||
		got.Jobs[1].HeadBranch != "" {
		t.Errorf("jobs = %+v; want the recorded branch and commit, and none", got.Jobs)
	}
}

// A LIST SHOWS ONLY THE REPOSITORIES THE CALLER MAY SEE, never a job whose
// repository was not recorded, newest first.
func TestAListShowsOnlyWhatTheCallerMaySee(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{rows: []alloc.JobSummary{row(1, "acme/api", 3), row(2, "acme/secret", 2), row(3, "", 1),
		row(4, "ACME/Api", 4)}}
	code, body := get(t, newAPI(t, jobs), grantFor(t, "acme/api"), "/api/v1/jobs", "/api/v1/jobs")
	got, next := leasesOf(t, body)
	if code != http.StatusOK || strings.Join(got, ",") != lease(1)+","+lease(4) || next != "" {
		t.Errorf("%d: %v, next %q; want acme/api's two, newest first, and no more", code, got, next)
	}
}

// A JOB SAYS WHERE IT IS AND HOW LONG IT WAITED AND RAN, by the rules every report
// counts them by, and a time not recorded is null, never a zero.
func TestAJobSaysItsStateAndItsTimes(t *testing.T) {
	t.Parallel()

	ptr := func(ms int64) *int64 { return &ms }
	start := now.Add(-10 * time.Minute)
	for name, tc := range map[string]struct {
		queued, started, resultAt, result, conclusion string
		state                                         api.JobState
		wait, run                                     *int64
	}{
		"assigned, not started":         {state: api.JobWaiting},
		"queued at GitHub, not started": {queued: stamp(start.Add(-time.Minute)), state: api.JobWaiting},
		"running":                       {queued: stamp(start.Add(-90 * time.Second)), started: stamp(start), state: api.JobRunning, wait: ptr(90_000)},
		"finished": {queued: stamp(start.Add(-2 * time.Second)), started: stamp(start),
			resultAt: stamp(start.Add(5 * time.Minute)), result: "succeeded", conclusion: "done",
			state: api.JobFinished, wait: ptr(2000), run: ptr(300_000)},
		"finished with no queue time": {started: stamp(start), resultAt: stamp(start.Add(time.Minute)),
			result: "failed", state: api.JobFinished, run: ptr(60_000)},
		"a result before its start": {started: stamp(start), resultAt: stamp(start.Add(-time.Second)),
			result: "failed", state: api.JobFinished},
		"two clocks a little apart": {queued: stamp(start.Add(time.Second)), started: stamp(start),
			state: api.JobRunning, wait: ptr(-1000)},
		"its lease ended with no result": {started: stamp(start), conclusion: "failed", state: api.JobEnded},
	} {
		r := row(1, "acme/api", 1)
		r.GitHubQueuedAt, r.StartedAt, r.ResultAt, r.Result, r.Conclusion = tc.queued, tc.started, tc.resultAt,
			tc.result, tc.conclusion
		code, body := get(t, newAPI(t, &fakeJobs{rows: []alloc.JobSummary{r}}), grantFor(t, "acme/api"),
			"/api/v1/jobs", "/api/v1/jobs")

		var raw struct {
			Jobs []map[string]json.RawMessage `json:"jobs"`
		}
		if err := json.Unmarshal(body, &raw); err != nil || code != http.StatusOK || len(raw.Jobs) != 1 {
			t.Fatalf("%s: %d %v %s", name, code, err, body)
		}
		j := raw.Jobs[0]
		want := func(v *int64) string {
			if v == nil {
				return "null"
			}

			return fmt.Sprint(*v)
		}
		if string(j["state"]) != `"`+string(tc.state)+`"` || string(j["wait_ms"]) != want(tc.wait) ||
			string(j["run_ms"]) != want(tc.run) {
			t.Errorf("%s: state %s, wait_ms %s, run_ms %s; want %q, %s, %s", name, j["state"], j["wait_ms"],
				j["run_ms"], tc.state, want(tc.wait), want(tc.run))
		}
	}
}

// THE CALLER'S NARROWING: the repository and the workflow's owner and name
// without case, a workflow on every ref or exactly one, never a longer ref.
func TestAListNarrowsToWhatWasAskedFor(t *testing.T) {
	t.Parallel()

	r1, r2, r3, r4 := row(1, "acme/api", 1), row(2, "acme/api", 2), row(3, "acme/web", 3), row(4, "acme/api", 4)
	r2.WorkflowRef = "acme/api/.github/workflows/ci.yml@refs/heads/feature"
	r4.WorkflowRef = "acme/api/.github/workflows/ci.yml@refs/heads/main@extra"
	r3.Tier = "large"
	// R1 SUCCEEDED, R2 FAILED, R3 RUNS, and R4 WAITS.
	r1.Result, r1.StartedAt = "succeeded", r1.QueuedAt
	r2.Result, r2.StartedAt = "failed", r2.QueuedAt
	r3.StartedAt = r3.QueuedAt
	a := newAPI(t, &fakeJobs{rows: []alloc.JobSummary{r1, r2, r3, r4}})
	g := grantFor(t, "acme/api", "acme/web")

	for query, want := range map[string][]int{
		"repository=ACME/Web":                                                    {3},
		"workflow=Acme/API/.github/workflows/ci.yml":                             {1, 2, 4},
		"workflow=acme/api/.github/workflows/ci.yml@refs/heads/main":             {1},
		"workflow=acme/api/.github/workflows/CI.yml":                             nil,
		"workflow=acme/api/.github/workflows/ci":                                 nil,
		"tier=large":                                                             {3},
		"since=" + now.Add(-150*time.Second).Format(time.RFC3339):                {1, 2},
		"until=" + now.Add(-150*time.Second).Format(time.RFC3339):                {3, 4},
		"repository=acme/api&workflow=acme/api/.github/workflows/ci.yml&limit=1": {1},
		"state=finished":                  {1, 2},
		"state=running":                   {3},
		"state=waiting":                   {4},
		"state=ended":                     nil,
		"result=failed":                   {2},
		"state=finished&result=succeeded": {1},
		"result=cancelled":                nil,
	} {
		code, body := get(t, a, g, "/api/v1/jobs", "/api/v1/jobs?"+query)
		got, _ := leasesOf(t, body)
		var wantLeases []string
		for _, n := range want {
			wantLeases = append(wantLeases, lease(n))
		}
		if code != http.StatusOK || !slices.Equal(got, wantLeases) {
			t.Errorf("%s: %d %v; want %v", query, code, got, wantLeases)
		}
	}
}

// A PAGE'S CURSOR CONTINUES THE LIST WITHOUT REPEATS OR GAPS, a scan that reaches
// its budget answers short, with a cursor, rather than reading on, and no cursor
// shows the rows it passed.
func TestAListPagesAndBoundsItsScan(t *testing.T) {
	t.Parallel()

	var rows []alloc.JobSummary
	for i := range 7000 {
		repo := "acme/secret"
		if i == 0 || i == 1 || i == 6999 {
			repo = "acme/api"
		}
		rows = append(rows, row(i+1, repo, i+1))
	}
	a := newAPI(t, &fakeJobs{rows: rows})
	g := grantFor(t, "acme/api")
	window := "&since=" + now.Add(-200*time.Hour).Format(time.RFC3339)

	_, body := get(t, a, g, "/api/v1/jobs", "/api/v1/jobs?limit=1"+window)
	first, next := leasesOf(t, body)
	if !slices.Equal(first, []string{lease(1)}) || next == "" {
		t.Fatalf("first page %v, next %q", first, next)
	}

	_, body = get(t, a, g, "/api/v1/jobs", "/api/v1/jobs?limit=1"+window+"&cursor="+next)
	second, next := leasesOf(t, body)
	if !slices.Equal(second, []string{lease(2)}) || next == "" {
		t.Fatalf("second page %v, next %q", second, next)
	}

	_, body = get(t, a, g, "/api/v1/jobs", "/api/v1/jobs?limit=5"+window+"&cursor="+next)
	third, next := leasesOf(t, body)
	if len(third) != 0 || next == "" {
		t.Fatalf("a scan through 5000 rows nobody may see answered %v, next %q; want an empty page that "+
			"says to go on", third, next)
	}
	raw, err := base64.RawURLEncoding.DecodeString(next)
	if err != nil {
		t.Fatalf("the cursor is not base64url: %v", err)
	}
	if strings.Contains(string(raw), lease(5002)) || strings.Contains(next, lease(5002)) ||
		strings.Contains(string(raw), rows[5001].QueuedAt[:10]) {
		t.Errorf("the cursor past rows the caller may not see shows one of them: %q", raw)
	}

	_, body = get(t, a, g, "/api/v1/jobs", "/api/v1/jobs?limit=5"+window+"&cursor="+next)
	last, next := leasesOf(t, body)
	if !slices.Equal(last, []string{lease(7000)}) || next != "" {
		t.Fatalf("the last page %v, next %q; want the oldest visible job and the end", last, next)
	}
}

// A CURSOR IS ITS FILTERS' (#519): carried to other narrowing or another window it
// would skip what they match above it, so it is refused; a page of another size takes it.
func TestACursorIsItsFilters(t *testing.T) {
	t.Parallel()

	r1, r2, r3 := row(1, "acme/api", 1), row(2, "acme/api", 2), row(3, "acme/api", 3)
	r1.Result, r1.StartedAt = "failed", r1.QueuedAt
	r3.Result, r3.StartedAt = "failed", r3.QueuedAt
	a := newAPI(t, &fakeJobs{rows: []alloc.JobSummary{r1, r2, r3}})
	g := grantFor(t, "acme/api")
	window := "&since=" + now.Add(-time.Hour).Format(time.RFC3339) + "&until=" + now.Format(time.RFC3339)

	_, body := get(t, a, g, "/api/v1/jobs", "/api/v1/jobs?result=failed&limit=1"+window)
	_, next := leasesOf(t, body)
	if next == "" {
		t.Fatal("no cursor")
	}
	// ONE FIELD CHANGED A CASE, so each part of the binding is held on its own.
	since, until := "&since="+now.Add(-time.Hour).Format(time.RFC3339), "&until="+now.Format(time.RFC3339)
	for _, query := range []string{
		"result=failed&state=finished&limit=1" + window,
		"result=succeeded&limit=1" + window,
		"result=failed&tier=large&limit=1" + window,
		"result=failed&repository=acme/api&limit=1" + window,
		"result=failed&limit=1&since=" + now.Add(-2*time.Hour).Format(time.RFC3339) + until,
		"result=failed&limit=1" + since + "&until=" + now.Add(time.Minute).Format(time.RFC3339),
		"result=failed&limit=1" + since,
		"limit=1" + window,
	} {
		if code, body := get(t, a, g, "/api/v1/jobs", "/api/v1/jobs?"+query+"&cursor="+next); code != http.StatusBadRequest {
			t.Errorf("%s: a cursor carried to other filters answered %d %s; want it refused", query, code, body)
		}
	}
	// THE SAME NARROWING SPELLED ANOTHER WAY keeps it: an instant with its fraction, in another zone.
	same := "result=failed&limit=1&since=" + now.Add(-time.Hour).Format("2006-01-02T15:04:05.000Z07:00") +
		"&until=" + url.QueryEscape(now.In(time.FixedZone("x", 3600)).Format(time.RFC3339))
	if code, body := get(t, a, g, "/api/v1/jobs", "/api/v1/jobs?"+same+"&cursor="+next); code != http.StatusOK {
		t.Errorf("the same window spelled another way refused its cursor: %d %s", code, body)
	}
	code, body := get(t, a, g, "/api/v1/jobs", "/api/v1/jobs?result=failed&limit=5"+window+"&cursor="+next)
	got, _ := leasesOf(t, body)
	if code != http.StatusOK || !slices.Equal(got, []string{lease(3)}) {
		t.Errorf("the cursor with its own filters and another page size: %d %v; want the next failed job", code, got)
	}
}

// A CURSOR ANOTHER PROCESS HANDED OUT, OR ONE TAMPERED WITH, IS REFUSED, and the
// list begins again.
func TestACursorFromElsewhereIsRefused(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{rows: []alloc.JobSummary{row(1, "acme/api", 1), row(2, "acme/api", 2)}}
	before, after := newAPI(t, jobs), newAPI(t, jobs)
	g := grantFor(t, "acme/api")

	_, body := get(t, before, g, "/api/v1/jobs", "/api/v1/jobs?limit=1")
	_, next := leasesOf(t, body)
	if next == "" {
		t.Fatal("no cursor")
	}
	if code, body := get(t, before, g, "/api/v1/jobs", "/api/v1/jobs?limit=1&cursor="+next); code != http.StatusOK {
		t.Fatalf("the cursor, intact, at the process that handed it out: %d %s", code, body)
	}

	// TAMPERED WITH UNDER THE KEY THAT SEALED IT, so only the tampering refuses it:
	// one sealed byte flipped, and the cursor encoded again.
	sealed, err := base64.RawURLEncoding.DecodeString(next)
	if err != nil {
		t.Fatalf("the cursor is not base64url: %v", err)
	}
	sealed[len(sealed)-1] ^= 1
	tampered := base64.RawURLEncoding.EncodeToString(sealed)

	for name, c := range map[string]struct {
		at     *api.API
		cursor string
	}{
		"another process's": {after, next},
		"tampered":          {before, tampered},
	} {
		code, body := get(t, c.at, g, "/api/v1/jobs", "/api/v1/jobs?limit=1&cursor="+c.cursor)
		if code != http.StatusBadRequest || codeOf(t, body) != api.CodeBadRequest {
			t.Errorf("%s cursor: %d %s", name, code, body)
		}
	}
}

// A PARAMETER GIVEN AND NOT UNDERSTOOD IS REFUSED, never read as none, nothing
// is read for it, and the refusal repeats nothing the request wrote.
func TestAListRefusesWhatItDoesNotUnderstand(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{rows: []alloc.JobSummary{row(1, "acme/api", 1)}}
	a := newAPI(t, jobs)
	g := grantFor(t, "acme/api")
	for _, query := range []string{
		"repository=acme", "repository=", "repository=a/b/c", "workflow=acme/api", "workflow=acme/api/ci.yml@",
		"limit=0", "limit=201", "limit=x", "since=yesterday",
		"since=" + now.Format(time.RFC3339) + "&until=" + now.Add(-time.Hour).Format(time.RFC3339),
		"cursor=!!", "cursor=e30", "tier=a&tier=b", "page=2", "%3Cscript%3E=1",
		"state=done", "state=", "result=Failed", "result=", "result=" + strings.Repeat("a", 33), "state=running&result=failed",
		"state=finished&result=%ZZ", "repository=acme%2Fapi&tier=%",
	} {
		code, body := get(t, a, g, "/api/v1/jobs", "/api/v1/jobs?"+query)
		if code != http.StatusBadRequest || codeOf(t, body) != api.CodeBadRequest || strings.Contains(string(body), "<script>") {
			t.Errorf("%s: %d %s", query, code, body)
		}
	}
	if jobs.pages() != 0 {
		t.Errorf("a refused list read the ledger %d times", jobs.pages())
	}
}

// A LIST THE LEDGER CANNOT ANSWER IS COULD-NOT-TELL, never an empty list.
func TestAListTheLedgerCannotAnswerIsUnknown(t *testing.T) {
	t.Parallel()

	code, body := get(t, newAPI(t, &fakeJobs{err: errors.New("disk on fire")}), grantFor(t, "acme/api"),
		"/api/v1/jobs", "/api/v1/jobs")
	if code != http.StatusServiceUnavailable || codeOf(t, body) != api.CodeUnavailable ||
		strings.Contains(string(body), "disk on fire") {
		t.Errorf("%d %s", code, body)
	}
}

// ONE JOB IS ANSWERED ONLY TO WHO MAY SEE ITS REPOSITORY, without what can be
// another job's or is the operator's alone; one they may not see is answered as
// one that does not exist, read no further than its own row; and one the ledger
// cannot read is could-not-tell.
func TestAJobIsAnsweredOnlyToWhoMaySeeIt(t *testing.T) {
	t.Parallel()

	results := guestreport.TestResults{Suites: []guestreport.SuiteCases{{Name: "unit", Tests: 1, Failures: 1,
		Cases: []guestreport.CaseResult{{Name: "TestX", Status: guestreport.CaseFailed, Message: "token=hunter2"}}}}}
	// PROVED BY GITHUB'S IDS for its run (#519), those the grant below is given for acme/api.
	ids := idsOf("acme/api")
	rec := jobrecord.Build(jobrecord.Parts{Job: alloc.JobRecord{LeaseID: lease(1), Tier: "small", Repo: "Acme/API",
		RunID: 9000, RequestID: 77, LaunchIncarnation: "inc-1", HolderIncarnation: "inc-2", GitHubRunID: 4242,
		RepositoryID: ids.RepositoryID, OwnerID: ids.OwnerID, RepositoryRunID: 4242},
		Tests: jobrecord.Tests{Results: &results}})
	jobs := &fakeJobs{records: map[string]jobrecord.Record{lease(1): rec}}

	code, body := get(t, newAPI(t, jobs), grantFor(t, "acme/api"), "/api/v1/jobs/{lease}", "/api/v1/jobs/"+lease(1))
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	// LISTED HERE, not read from jobrecord.WithheldFromReaders: a member taken off
	// that list must fail this test, not take its assertion with it.
	for _, k := range []string{"run_id", "request_id", "launch_incarnation", "holder_incarnation", "window"} {
		if _, ok := got[k]; ok {
			t.Errorf("the record answers %q, which a reader is not shown", k)
		}
	}
	if strings.Contains(string(body), "hunter2") || !strings.Contains(string(body), `"TestX"`) {
		t.Errorf("a failed case's message reached a reader, or the case did not: %s", body)
	}
	if got["github_run_id"] != float64(4242) || got["lease"] != lease(1) {
		t.Errorf("record = %v", got)
	}

	for name, tc := range map[string]struct {
		jobs   *fakeJobs
		lease  string
		status int
		code   apiwire.ErrorCode
	}{
		"another repository's": {jobs, lease(1), http.StatusNotFound, api.CodeNotFound},
		"one never assigned":   {&fakeJobs{}, lease(2), http.StatusNotFound, api.CodeNotFound},
		"not a lease":          {&fakeJobs{}, "not-a-lease", http.StatusNotFound, api.CodeNotFound},
		"an unreadable one":    {&fakeJobs{err: errors.New("x")}, lease(1), http.StatusServiceUnavailable, api.CodeUnavailable},
	} {
		before := tc.jobs.reads()
		code, body := get(t, newAPI(t, tc.jobs), grantFor(t, "acme/web"), "/api/v1/jobs/{lease}", "/api/v1/jobs/"+tc.lease)
		if code != tc.status || codeOf(t, body) != tc.code || tc.jobs.reads() != before {
			t.Errorf("%s: %d %s after %d reads past admission; want %d %s after none", name, code, body,
				tc.jobs.reads()-before, tc.status, tc.code)
		}
	}
}

// A RUN IS ITS JOBS THE CALLER MAY SEE IN THE REPOSITORY ASKED FOR (#519), attempt by attempt, the newest
// first and the one not recorded last; each attempt's start is its earliest and its length runs to its
// latest result, null while any of its jobs has none; a run of nothing they may see does not exist.
func TestARunIsItsJobsTheCallerMaySee(t *testing.T) {
	t.Parallel()

	at := func(minutes int) string { return stamp(now.Add(-time.Duration(minutes) * time.Minute)) }
	job := func(n int, repo string, attempt int64, started, result int) alloc.JobSummary {
		r := row(n, repo, 60-n)
		r.GitHubRunID, r.RunAttempt = 77, attempt
		if started > 0 {
			r.StartedAt = at(started)
		}
		if result > 0 {
			r.ResultAt, r.Result = at(result), "succeeded"
		}

		return r
	}
	rows := []alloc.JobSummary{
		job(1, "acme/api", 1, 40, 32), job(2, "acme/api", 1, 45, 30),
		job(3, "acme/api", 2, 20, 10), job(4, "acme/api", 2, 15, 0),
		job(5, "acme/api", 0, 5, 0), job(6, "acme/secret", 2, 20, 10), job(7, "Acme/API", 1, 48, 35),
		// 9 NEVER STARTED, so it is in no run.
		job(9, "acme/api", 1, 0, 0),
	}
	other := row(8, "acme/api", 1)
	other.GitHubRunID = 78
	a := newAPI(t, &fakeJobs{rows: append(rows, other)})
	g := grantFor(t, "acme/api", "Acme/API")

	code, body := get(t, a, g, "/api/v1/runs/{run}", "/api/v1/runs/77?repository=ACME/api")
	var got api.RunJobs
	if err := json.Unmarshal(body, &got); err != nil || code != http.StatusOK {
		t.Fatalf("%d %v %s", code, err, body)
	}
	var shape []string
	for _, at := range got.Attempts {
		var leases []string
		for _, j := range at.Jobs {
			leases = append(leases, j.Lease[30:])
		}
		run := "null"
		if at.RunMillis != nil {
			run = fmt.Sprint(*at.RunMillis / 60_000)
		}
		shape = append(shape, fmt.Sprintf("%d:%s:%s", at.Attempt, strings.Join(leases, ","), run))
	}
	// ATTEMPT 2 IS STILL RUNNING (job 4 has no result), so it has no length; attempt 1 ran from its
	// earliest start, job 7's 48 minutes ago though it was assigned after job 1, to its latest result,
	// 30 minutes ago; the secret repository's job is not shown.
	want := []string{"2:03,04:null", "1:01,02,07:18", "0:05:null"}
	if !slices.Equal(shape, want) || got.Attempts[1].StartedAt != at(48) {
		t.Errorf("attempts %v, attempt 1 started %s; want %v from %s", shape, got.Attempts[1].StartedAt, want, at(48))
	}

	for path, wantCode := range map[string]int{
		"/api/v1/runs/77?repository=acme/secret":  http.StatusNotFound,
		"/api/v1/runs/78?repository=acme/web":     http.StatusNotFound,
		"/api/v1/runs/077?repository=acme/api":    http.StatusNotFound,
		"/api/v1/runs/-1?repository=acme/api":     http.StatusNotFound,
		"/api/v1/runs/77":                         http.StatusBadRequest,
		"/api/v1/runs/77?repository=acme":         http.StatusBadRequest,
		"/api/v1/runs/77?repository=acme/api&x=1": http.StatusBadRequest,
		"/api/v1/runs/77?repository=%ZZ":          http.StatusBadRequest,
	} {
		if code, body := get(t, a, g, "/api/v1/runs/{run}", path); code != wantCode {
			t.Errorf("%s: %d %s; want %d", path, code, body, wantCode)
		}
	}
	if code, _ := get(t, newAPI(t, &fakeJobs{err: errors.New("disk on fire")}), g, "/api/v1/runs/{run}",
		"/api/v1/runs/77?repository=acme/api"); code != http.StatusServiceUnavailable {
		t.Errorf("a run the ledger could not read answered %d; want 503", code)
	}
	// A REPOSITORY THE CALLER MAY NOT SEE is answered without a read, so a read that fails never makes
	// it could-not-tell.
	failing := &fakeJobs{err: errors.New("disk on fire")}
	if code, _ := get(t, newAPI(t, failing), grantFor(t, "acme/web"), "/api/v1/runs/{run}",
		"/api/v1/runs/77?repository=acme/api"); code != http.StatusNotFound || failing.runReads != 0 {
		t.Errorf("a run of a repository the caller may not see answered %d after %d reads; want 404 after none", code,
			failing.runReads)
	}
}

// A RUN IS BOUNDED BY WHAT THE CALLER MAY SEE OF IT (#519): past a thousand of their jobs it is partial
// and its newest are left out, a thousand exactly is whole, rows they may not see never make it partial
// until the scan's own bound, which is could-not-tell and so partial, never a run of none; and a
// partial run's attempts have no length.
func TestARunIsBoundedByWhatTheCallerMaySee(t *testing.T) {
	t.Parallel()

	g := grantFor(t, "acme/api")
	jobs := func(n int, repo string) []alloc.JobSummary {
		var out []alloc.JobSummary
		for i := range n {
			r := row(i+1, repo, 0)
			r.QueuedAt = stamp(now.Add(time.Duration(i) * time.Second))
			r.GitHubRunID, r.RunAttempt = 9, 1
			r.StartedAt, r.ResultAt, r.Result = r.QueuedAt, stamp(now.Add(time.Hour)), "succeeded"
			out = append(out, r)
		}

		return out
	}
	read := func(rows []alloc.JobSummary) (int, api.RunJobs) {
		var got api.RunJobs
		fake := &fakeJobs{rows: rows}
		code, body := get(t, newAPI(t, fake), g, "/api/v1/runs/{run}", "/api/v1/runs/9?repository=acme/api")
		if fake.runLimit != 2001 {
			t.Errorf("the run was read with a limit of %d; want 2001", fake.runLimit)
		}
		if code == http.StatusOK {
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
		}

		return code, got
	}

	if code, got := read(jobs(1000, "acme/api")); code != http.StatusOK || got.Partial || len(got.Attempts[0].Jobs) != 1000 || got.Attempts[0].RunMillis == nil {
		t.Errorf("a thousand jobs: %d, partial %v; want whole, with a length", code, got.Partial)
	}
	code, got := read(jobs(1001, "acme/api"))
	if code != http.StatusOK || !got.Partial || len(got.Attempts[0].Jobs) != 1000 || got.Attempts[0].RunMillis != nil ||
		got.Attempts[0].Jobs[999].Lease != lease(1000) {
		t.Errorf("a thousand and one jobs: %d, partial %v; want partial, the oldest thousand, no length", code, got.Partial)
	}
	hidden := append(jobs(5, "acme/secret"), jobs(1000, "acme/api")...)
	for i := range hidden[5:] {
		hidden[5+i].LeaseID = lease(5000 + i)
		hidden[5+i].QueuedAt = stamp(now.Add(time.Hour + time.Duration(i)*time.Second))
	}
	code, got = read(hidden)
	var shown []string
	for _, j := range got.Attempts[0].Jobs {
		shown = append(shown, j.Lease)
	}
	var theirs []string
	for i := range 1000 {
		theirs = append(theirs, lease(5000+i))
	}
	if code != http.StatusOK || got.Partial || !slices.Equal(shown, theirs) {
		t.Errorf("a thousand of theirs and five hidden: %d, partial %v, %d shown; want whole, every one of theirs", code,
			got.Partial, len(shown))
	}
	// A RUN WHOLLY OF ANOTHER REPOSITORY, however large, answers as one that does not exist.
	if code, _ := read(jobs(2001, "acme/secret")); code != http.StatusNotFound {
		t.Errorf("a large run of a repository they may not see answered %d; want 404, as a run that does not exist", code)
	}
	if code, _ := read(nil); code != http.StatusNotFound {
		t.Errorf("a run that does not exist answered %d; want 404", code)
	}
	// A SCAN THAT REACHED ITS OWN BOUND is could-not-tell, and so partial.
	if code, got := read(jobs(2001, "acme/api")); code != http.StatusOK || !got.Partial || len(got.Attempts[0].Jobs) != 1000 {
		t.Errorf("a scan that reached its bound: %d, partial %v; want partial, a thousand shown", code, got.Partial)
	}
}

// A GRANT NARROWED WHILE A RUN WAS READ shows nothing of it (#519): the scope is read again after
// the read, and a grant that narrowed has ended.
func TestARunIsNotShownToAGrantNarrowedWhileItWasRead(t *testing.T) {
	t.Parallel()

	g := grantFor(t, "acme/api")
	r := row(1, "acme/api", 1)
	r.GitHubRunID, r.RunAttempt, r.StartedAt = 9, 1, r.QueuedAt
	fake := &fakeJobs{rows: []alloc.JobSummary{r}, onRunRead: func() { g.Rescope(testScope(nil, []string{"acme/web"})) }}
	if code, body := get(t, newAPI(t, fake), g, "/api/v1/runs/{run}", "/api/v1/runs/9?repository=acme/api"); code != http.StatusNotFound {
		t.Errorf("a grant narrowed while its run was read answered %d %s; want 404", code, body)
	}

	// NARROWED TO A SCOPE THAT STILL SEES THE REPOSITORY, the grant has ended all the same, and what
	// it authorised ends with it.
	both := grantFor(t, "acme/api", "acme/web")
	still := &fakeJobs{rows: []alloc.JobSummary{r}, onRunRead: func() { both.Rescope(testScope(nil, []string{"acme/api"})) }}
	if code, body := get(t, newAPI(t, still), both, "/api/v1/runs/{run}", "/api/v1/runs/9?repository=acme/api"); code != http.StatusNotFound {
		t.Errorf("a grant that ended while its run was read answered %d %s; want 404", code, body)
	}

	// A READ THAT FAILED BECAUSE ITS GRANT WAS REVOKED is the revocation's answer, 404, never could-not-tell.
	revoked := grantFor(t, "acme/api")
	failed := &fakeJobs{err: errors.New("context canceled"), onRunRead: revoked.End}
	if code, body := get(t, newAPI(t, failed), revoked, "/api/v1/runs/{run}", "/api/v1/runs/9?repository=acme/api"); code != http.StatusNotFound {
		t.Errorf("a read its grant's revocation ended answered %d %s; want 404", code, body)
	}
	// A REQUEST THAT ONLY RAN OUT OF TIME, its grant holding, is could-not-tell, never a run of none.
	slow := grantFor(t, "acme/api")
	timed := &fakeJobs{rows: []alloc.JobSummary{r}}
	ctx, cancel := context.WithCancel(webauth.WithGrant(t.Context(), slow))
	timed.onRunRead = cancel
	rec := httptest.NewRecorder()
	newAPI(t, timed).ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/runs/9?repository=acme/api", http.NoBody))
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), lease(1)) {
		t.Errorf("a request that ran out of time answered %d %s; want 503 and no job", rec.Code, rec.Body.String())
	}
	// A ROW WHOSE NAME IS OUTSIDE ASCII, which the ledger's LOWER might fold to the name asked, is
	// admitted to nobody.
	kelvin := r
	kelvin.Repo = "acme/api\u212a"
	if code, _ := get(t, newAPI(t, &fakeJobs{rows: []alloc.JobSummary{kelvin}}), grantFor(t, "acme/api\u212a", "acme/apik"), "/api/v1/runs/{run}",
		"/api/v1/runs/9?repository=acme/apik"); code != http.StatusNotFound {
		t.Errorf("a row named outside ASCII was admitted: %d", code)
	}
	// A NAME GITHUB WOULD NOT GIVE is refused before anything is read.
	if code, _ := get(t, newAPI(t, &fakeJobs{}), g, "/api/v1/runs/{run}", "/api/v1/runs/9?repository=acme/%C3%A1pi"); code != http.StatusBadRequest {
		t.Errorf("a repository named outside ASCII answered %d; want 400", code)
	}
}

// AN ATTEMPT'S LENGTH NEEDS EVERY JOB'S OWN RUN (#519): one job's result recorded before its start is
// not hidden by another's, and the attempt has no length.
func TestAnAttemptsLengthNeedsEveryJobsOwnRun(t *testing.T) {
	t.Parallel()

	a1, a2 := row(1, "acme/api", 30), row(2, "acme/api", 20)
	for _, r := range []*alloc.JobSummary{&a1, &a2} {
		r.GitHubRunID, r.RunAttempt, r.Result = 5, 1, "succeeded"
	}
	a1.StartedAt, a1.ResultAt = stamp(now.Add(-30*time.Minute)), stamp(now.Add(-20*time.Minute))
	a2.StartedAt, a2.ResultAt = stamp(now.Add(-time.Minute)), stamp(now.Add(-10*time.Minute))
	_, body := get(t, newAPI(t, &fakeJobs{rows: []alloc.JobSummary{a1, a2}}), grantFor(t, "acme/api"), "/api/v1/runs/{run}",
		"/api/v1/runs/5?repository=acme/api")
	var got api.RunJobs
	if err := json.Unmarshal(body, &got); err != nil || len(got.Attempts) != 1 || got.Attempts[0].RunMillis != nil {
		t.Errorf("an attempt with a job whose result came before its start: %s; want no length", body)
	}
}

// A REPOSITORY IS BOUND AS IT IS MATCHED: case folded as EqualFold folds it, so a cursor follows a
// repository spelled in another case and no other.
func TestACursorFollowsItsRepositoryInAnyCase(t *testing.T) {
	t.Parallel()

	rows := []alloc.JobSummary{row(1, "acme/api", 1), row(2, "acme/api", 2), row(3, "acme/api", 3)}
	a := newAPI(t, &fakeJobs{rows: rows})
	g := grantFor(t, "acme/api")
	_, body := get(t, a, g, "/api/v1/jobs", "/api/v1/jobs?repository=acme/api&limit=1")
	_, next := leasesOf(t, body)
	if code, body := get(t, a, g, "/api/v1/jobs", "/api/v1/jobs?repository=ACME/Api&limit=1&cursor="+next); code != http.StatusOK {
		t.Errorf("the repository in another case refused its cursor: %d %s", code, body)
	}
	if code, _ := get(t, a, g, "/api/v1/jobs", "/api/v1/jobs?repository=acme/apı&limit=1&cursor="+next); code != http.StatusBadRequest {
		t.Errorf("a repository EqualFold does not match took the cursor: %d", code)
	}
}
