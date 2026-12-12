package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/webauth"
)

// fact is a job of repo on tier that GitHub queued wait before it started, started
// minutes ago and ran for run; a zero run has no result yet.
func fact(n int, repo, tier string, wait, run time.Duration) alloc.JobFact {
	started := now.Add(-time.Hour)
	f := alloc.JobFact{LeaseID: lease(n), Tier: tier, Repo: repo,
		WorkflowRef: repo + "/.github/workflows/ci.yml@refs/heads/main", JobName: "build",
		StartedAt: started, GitHubQueuedAt: started.Add(-wait), VCPU: 2}
	if run > 0 {
		f.ResultAt = started.Add(run)
	}

	return f
}

// statsAPI is the API over jobs on a clock the test moves.
func statsAPI(t *testing.T, jobs *fakeJobs) (*api.API, func(time.Duration)) {
	t.Helper()

	var mu sync.Mutex
	at := now
	a, err := api.New(jobs, nil, nil, nil, func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		return at
	})
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}

	return a, func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		at = at.Add(d)
	}
}

func statsOf(t *testing.T, code int, body []byte) api.JobStats {
	t.Helper()

	var s api.JobStats
	if err := json.Unmarshal(body, &s); err != nil || code != http.StatusOK {
		t.Fatalf("%d %v %s", code, err, body)
	}

	return s
}

// THE FIGURES ARE OF THE JOBS THE CALLER MAY SEE AND NOTHING ELSE: another repository's
// job, slower than every one of theirs and on a tier of its own, reaches no tier, no
// workflow, no count and no exemplar.
func TestStatisticsCountOnlyWhatTheCallerMaySee(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{facts: []alloc.JobFact{
		fact(1, "acme/api", "small", time.Second, time.Minute),
		fact(2, "acme/secret", "large", time.Hour, 5*time.Hour),
		fact(3, "acme/secret", "small", time.Hour, 5*time.Hour),
		fact(4, "", "small", time.Hour, 5*time.Hour),
	}}
	a, _ := statsAPI(t, jobs)
	code, body := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	s := statsOf(t, code, body)

	if len(s.Tiers) != 1 || s.Tiers[0].Tier != "small" || s.Tiers[0].Jobs != 1 {
		t.Fatalf("tiers = %+v; want small alone, with the one job acme/api ran", s.Tiers)
	}
	if len(s.SlowestWorkflows) != 1 || s.SlowestWorkflows[0].Workflow != "acme/api/.github/workflows/ci.yml" {
		t.Errorf("workflows = %+v; want acme/api's alone", s.SlowestWorkflows)
	}
	for _, l := range []string{lease(2), lease(3), lease(4)} {
		if strings.Contains(string(body), l) {
			t.Errorf("the answer names %s, a job of a repository the caller may not see:\n%s", l, body)
		}
	}

	// ASKED FOR BY NAME, another repository is still not the caller's to see.
	for _, target := range []string{"?repository=acme/secret", "?repository=acme/secret&tier=large", "?tier=large"} {
		code, body := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats"+target)
		if s := statsOf(t, code, body); len(s.Tiers) != 0 || len(s.SlowestWorkflows) != 0 {
			t.Errorf("%s answered %s; want nothing of acme/secret's", target, body)
		}
	}
}

// EACH TIER'S PERCENTILES ARE NEAREST RANK, EACH WITH THE JOB THAT HOLDS IT, as every billet
// report counts them; a job with no result counts as a job and in no run; CPU used is what
// the host measured over what was charged, and null, never zero, where it measured none.
func TestStatisticsAreEachTiersPercentilesAndUse(t *testing.T) {
	t.Parallel()

	var facts []alloc.JobFact
	for i := 1; i <= 10; i++ {
		facts = append(facts, fact(i, "acme/api", "small", time.Duration(i)*time.Second, time.Duration(i)*time.Minute))
	}
	// Measured: 2 vCPUs for a minute, 60 s of CPU used in it; and 2 for two minutes, 30 s used.
	// 90 s of 360 s is 0.25, which an average of the two jobs' own shares (0.3125) is not.
	facts[0].Usage = &alloc.JobUsage{WindowMillis: 60_000, CPUUserMicros: 50_000_000, CPUSystemMicros: 10_000_000}
	facts[1].Usage = &alloc.JobUsage{WindowMillis: 120_000, CPUUserMicros: 30_000_000}
	// A report that did not measure CPU is not idle, nor one with no window to measure over.
	facts[2].Usage = &alloc.JobUsage{WindowMillis: 60_000, Unmeasured: []string{alloc.UsageCPU}}
	facts[3].Usage = &alloc.JobUsage{CPUUserMicros: 1_000_000}
	facts = append(facts, fact(11, "acme/api", "small", 0, 0), fact(12, "acme/api", "large", 0, 0))
	facts[11].GitHubQueuedAt = time.Time{}

	a, _ := statsAPI(t, &fakeJobs{facts: facts})
	code, body := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	s := statsOf(t, code, body)

	if len(s.Tiers) != 2 || s.Tiers[0].Tier != "large" || s.Tiers[1].Tier != "small" {
		t.Fatalf("tiers = %+v; want large and small, by name", s.Tiers)
	}

	large, small := s.Tiers[0], s.Tiers[1]
	ms := func(p *int64) string {
		if p == nil {
			return "null"
		}

		return fmt.Sprint(*p)
	}
	got := fmt.Sprintf("%d %d %s %s %s %s %s %s", small.Jobs, small.Run.Count, ms(small.Run.P50Millis), small.Run.P50Lease,
		ms(small.Run.P90Millis), small.Run.P90Lease, ms(small.Run.P99Millis), small.Run.P99Lease)
	want := fmt.Sprintf("11 10 300000 %s 540000 %s 600000 %s", lease(5), lease(9), lease(10))
	if got != want {
		t.Errorf("small's runs = %s; want %s", got, want)
	}
	if small.Wait.Count != 11 || ms(small.Wait.P50Millis) != "5000" || small.Wait.P50Lease != lease(5) {
		t.Errorf("small's waits = %+v; want eleven, p50 the sixth, 5 s at lease 5 (lease 11 waited 0)", small.Wait)
	}
	if want := 2 * 55.0 / 60; small.VCPUHours == nil || *small.VCPUHours < want-1e-9 || *small.VCPUHours > want+1e-9 ||
		small.VCPUJobs != 10 {
		t.Errorf("small's vCPU-hours = %v over %d jobs; want %v over 10", small.VCPUHours, small.VCPUJobs, want)
	}
	if small.CPUMeasured != 2 || small.CPUUsed == nil || *small.CPUUsed != 0.25 {
		t.Errorf("small's CPU = %v over %d jobs; want 90 s of 360 s charged, 0.25, over 2", small.CPUUsed, small.CPUMeasured)
	}
	if large.Jobs != 1 || large.Run.Count != 0 || large.Run.P50Millis != nil || large.Wait.Count != 0 ||
		large.CPUUsed != nil || large.CPUMeasured != 0 || large.VCPUHours != nil || large.VCPUJobs != 0 {
		t.Errorf("large = %+v; want one job, no wait, no run and nothing measured", large)
	}

	var raw struct {
		Tiers []map[string]json.RawMessage `json:"tiers"`
	}
	if err := json.Unmarshal(body, &raw); err != nil || string(raw.Tiers[0]["cpu_used"]) != "null" ||
		string(raw.Tiers[0]["vcpu_hours"]) != "null" {
		t.Errorf("large's cpu_used is %s and vcpu_hours %s; want null, never a zero", raw.Tiers[0]["cpu_used"],
			raw.Tiers[0]["vcpu_hours"])
	}
}

// THE SLOWEST WORKFLOWS ARE BY THEIR RUNS' P90, THE SLOWEST FIRST, AT MOST TEN, one workflow on
// every ref counted as one, and one with no run recorded named nowhere.
func TestTheSlowestWorkflowsAreTheTenSlowestAtP90(t *testing.T) {
	t.Parallel()

	var facts []alloc.JobFact
	for i := 1; i <= 12; i++ {
		f := fact(i, "acme/api", "small", 0, time.Duration(i)*time.Minute)
		f.WorkflowRef = fmt.Sprintf("acme/api/.github/workflows/w%02d.yml@refs/heads/main", i)
		facts = append(facts, f)
	}
	other := fact(13, "acme/api", "small", 0, 30*time.Minute)
	other.WorkflowRef = "acme/api/.github/workflows/w01.yml@refs/heads/feature"
	unrun := fact(14, "acme/api", "small", 0, 0)
	unrun.WorkflowRef = "acme/api/.github/workflows/never.yml@refs/heads/main"
	unnamed := fact(15, "acme/api", "small", 0, 5*time.Hour)
	unnamed.WorkflowRef = ""
	facts = append(facts, other, unrun, unnamed)

	a, _ := statsAPI(t, &fakeJobs{facts: facts})
	code, body := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	s := statsOf(t, code, body)

	var names []string
	for _, w := range s.SlowestWorkflows {
		names = append(names, strings.TrimPrefix(w.Workflow, "acme/api/.github/workflows/"))
	}
	if strings.Join(names, ",") != "w01.yml,w12.yml,w11.yml,w10.yml,w09.yml,w08.yml,w07.yml,w06.yml,w05.yml,w04.yml" {
		t.Errorf("slowest = %v; want w01 (its two refs, 30 min at p90) then w12 down to w04, and no workflow not recorded",
			names)
	}
	if s.SlowestWorkflows[0].Jobs != 2 {
		t.Errorf("w01 counts %d jobs; want its two refs' two", s.SlowestWorkflows[0].Jobs)
	}
}

// ONE READ OF A WINDOW SERVES EVERY CALLER FOR A MINUTE, each narrowed to what they may see;
// another window is a read of its own, and a minute on the window is read again.
func TestStatisticsAreOneReadOfAWindowAMinute(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{facts: []alloc.JobFact{fact(1, "acme/api", "small", 0, time.Minute),
		fact(2, "acme/web", "small", 0, time.Minute)}}
	a, advance := statsAPI(t, jobs)

	_, apiBody := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	_, webBody := get(t, a, grantFor(t, "acme/web"), "/api/v1/jobs/stats", "/api/v1/jobs/stats?window=7d")
	if n := len(jobs.factReads()); n != 1 {
		t.Fatalf("two callers of one window read it %d times; want once", n)
	}
	if !strings.Contains(string(apiBody), lease(1)) || strings.Contains(string(apiBody), lease(2)) ||
		!strings.Contains(string(webBody), lease(2)) || strings.Contains(string(webBody), lease(1)) {
		t.Errorf("one shared read answered each caller beyond their scope:\n%s\n%s", apiBody, webBody)
	}
	if w := jobs.factReads()[0]; !w[1].Equal(now) || !w[0].Equal(now.Add(-7*24*time.Hour)) {
		t.Errorf("the default window read %v; want the seven days to now", w)
	}

	get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats?window=24h")
	if reads := jobs.factReads(); len(reads) != 2 || !reads[1][0].Equal(now.Add(-24*time.Hour)) {
		t.Errorf("another window's reads = %v; want a read of its own", reads)
	}

	advance(59 * time.Second)
	get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	if n := len(jobs.factReads()); n != 2 {
		t.Errorf("a window read again inside its minute: %d reads", n)
	}

	advance(time.Second)
	code, body := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	if n := len(jobs.factReads()); n != 3 {
		t.Errorf("a window a minute old was not read again: %d reads", n)
	}
	if s := statsOf(t, code, body); s.Until != now.Add(time.Minute).Format(time.RFC3339) {
		t.Errorf("until = %s; want the new read's", s.Until)
	}
}

// A READ THAT FAILED IS COULD-NOT-TELL AND KEPT BY NOBODY: the next request asks again.
func TestStatisticsThatCouldNotBeReadAreAskedAgain(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{factsErr: errors.New("disk on fire")}
	a, _ := statsAPI(t, jobs)
	code, body := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	if code != http.StatusServiceUnavailable || codeOf(t, body) != api.CodeUnavailable ||
		strings.Contains(string(body), "disk") {
		t.Fatalf("%d %s; want 503 could-not-tell, quoting nothing of the failure", code, body)
	}

	jobs.mu.Lock()
	jobs.factsErr = nil
	jobs.mu.Unlock()
	code, _ = get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	if code != http.StatusOK || len(jobs.factReads()) != 2 {
		t.Errorf("%d after %d reads; want a fresh read answered", code, len(jobs.factReads()))
	}
}

// THE CALLER'S NARROWING, the repository without case and the tier exactly, and a window
// that was partial says so.
func TestStatisticsNarrowToWhatWasAskedFor(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{partial: true, scopedPartial: true, facts: []alloc.JobFact{fact(1, "acme/api", "small", 0, time.Minute),
		fact(2, "acme/api", "large", 0, time.Minute), fact(3, "acme/web", "small", 0, time.Minute)}}
	a, _ := statsAPI(t, jobs)
	code, body := get(t, a, grantFor(t, "acme/api", "acme/web"), "/api/v1/jobs/stats",
		"/api/v1/jobs/stats?repository=ACME/Api&tier=small")
	s := statsOf(t, code, body)
	if len(s.Tiers) != 1 || s.Tiers[0].Tier != "small" || s.Tiers[0].Jobs != 1 || s.Tiers[0].Run.P50Lease != lease(1) {
		t.Errorf("tiers = %+v; want acme/api's one job on small", s.Tiers)
	}
	if !s.Partial || s.Window != "7d" {
		t.Errorf("partial %v, window %q; want a partial read said, over 7d", s.Partial, s.Window)
	}
}

// A REQUEST THE STATISTICS DO NOT UNDERSTAND IS REFUSED BEFORE ANYTHING IS READ, and one person
// asks at most thirty times a minute.
func TestStatisticsRefuseWhatTheyCannotAnswer(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{}
	a, _ := statsAPI(t, jobs)
	for _, target := range []string{"?window=1y", "?window=", "?since=2026-01-01T00:00:00Z", "?repository=acme",
		"?tier=a&tier=b"} {
		code, body := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats"+target)
		if code != http.StatusBadRequest || codeOf(t, body) != api.CodeBadRequest {
			t.Errorf("%s: %d %s; want 400", target, code, body)
		}
	}
	if n := len(jobs.factReads()); n != 0 {
		t.Errorf("a refused request read %d windows", n)
	}

	person := func(login, id, session string) *webauth.Grant {
		g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: login,
			SubjectID: id, SessionID: session}, webauth.NewScope(nil, []string{"acme/api"}), now.Add(time.Hour))
		t.Cleanup(g.End)

		return g
	}

	g := person("octocat", "1001", lease(900))
	for i := range 30 {
		if code, body := get(t, a, g, "/api/v1/jobs/stats", "/api/v1/jobs/stats"); code != http.StatusOK {
			t.Fatalf("request %d: %d %s", i+1, code, body)
		}
	}
	// THE SAME PERSON BY GITHUB'S ID, under a new login in another session.
	code, body := get(t, a, person("octocat-renamed", "1001", lease(901)), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	if code != http.StatusTooManyRequests || codeOf(t, body) != api.CodeTooManyRequests {
		t.Errorf("the 31st request in a minute, from another session of the same person: %d %s; want 429", code, body)
	}
	if code, body := get(t, a, person("hubot", "1002", lease(902)), "/api/v1/jobs/stats", "/api/v1/jobs/stats"); code != http.StatusOK {
		t.Errorf("another person's first request: %d %s; want 200", code, body)
	}
}

// ONE READ SERVES EVERY CALLER WAITING ON IT, and a caller that gives up fails nobody else:
// the read runs under a bound of its own, never the first caller's.
func TestAStatisticsReadIsSharedByThoseWaitingAndOutlivesAnyOne(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		jobs := &fakeJobs{gate: make(chan struct{}), facts: []alloc.JobFact{fact(1, "acme/api", "small", 0, time.Minute)}}
		a, _ := statsAPI(t, jobs)

		const callers = 4
		codes, wrote := make([]int, callers), make([]int, callers)
		first, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		for i := range callers {
			ctx := t.Context()
			if i == 0 {
				ctx = first
			}
			req := httptest.NewRequestWithContext(webauth.WithGrant(ctx, grantFor(t, "acme/api")), http.MethodGet,
				"/api/v1/jobs/stats", http.NoBody)
			wg.Go(func() {
				rec := httptest.NewRecorder()
				a.ServeHTTP(rec, req)
				codes[i], wrote[i] = rec.Code, rec.Body.Len()
			})

			// THE CALLER THAT WILL GIVE UP BEGINS THE READ: every other joins it.
			if i == 0 {
				synctest.Wait()
				if n := len(jobs.factReads()); n != 1 {
					t.Fatalf("the first caller began %d reads; want one", n)
				}
			}
		}

		synctest.Wait()
		if n := len(jobs.factReads()); n != 1 {
			t.Fatalf("%d callers waiting began %d reads; want one", callers, n)
		}

		cancel()
		synctest.Wait()
		close(jobs.gate)
		wg.Wait()

		if wrote[0] != 0 {
			t.Errorf("the caller that gave up was answered %d with %d bytes; want nothing written", codes[0], wrote[0])
		}
		for i := 1; i < callers; i++ {
			if codes[i] != http.StatusOK {
				t.Errorf("caller %d was answered %d; want the shared read's 200", i, codes[i])
			}
		}
		if n := len(jobs.factReads()); n != 1 {
			t.Errorf("%d reads; want the one", n)
		}
	})
}

// A WINDOW'S READ IS LET GO FIVE MINUTES AFTER IT WAS MADE, whether or not anybody asks again.
func TestAStatisticsReadIsLetGoWhenNobodyAsks(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		jobs := &fakeJobs{facts: []alloc.JobFact{fact(1, "acme/api", "small", 0, time.Minute)}}
		a, err := api.New(jobs, nil, nil, nil, time.Now)
		if err != nil {
			t.Fatalf("api.New: %v", err)
		}

		serve := func() {
			req := httptest.NewRequestWithContext(webauth.WithGrant(t.Context(), grantFor(t, "acme/api")),
				http.MethodGet, "/api/v1/jobs/stats", http.NoBody)
			a.ServeHTTP(httptest.NewRecorder(), req)
		}
		serve()
		synctest.Wait()
		if n := api.HeldStats(a); n != 1 {
			t.Fatalf("%d reads held after one; want 1", n)
		}

		time.Sleep(5*time.Minute - time.Second)
		synctest.Wait()
		if n := api.HeldStats(a); n != 1 {
			t.Errorf("%d reads held before five minutes; want 1", n)
		}

		time.Sleep(time.Second)
		synctest.Wait()
		if n := api.HeldStats(a); n != 0 {
			t.Errorf("%d reads held five minutes on, with nobody asking; want none", n)
		}
	})
}

// AT MOST A FEW REQUESTS COUNT AT ONCE: one past them waits for a place, and a caller that
// gives up while it waits is answered nothing.
func TestStatisticsAreCountedAFewAtATime(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		jobs := &fakeJobs{facts: []alloc.JobFact{fact(1, "acme/api", "small", 0, time.Minute)}}
		a, err := api.New(jobs, nil, nil, nil, time.Now)
		if err != nil {
			t.Fatalf("api.New: %v", err)
		}
		release := api.HoldStatsComputing(a)

		serve := func(ctx context.Context) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(webauth.WithGrant(ctx, grantFor(t, "acme/api")),
				http.MethodGet, "/api/v1/jobs/stats", http.NoBody)
			a.ServeHTTP(rec, req)

			return rec
		}

		gone, cancel := context.WithCancel(t.Context())
		var waited, abandoned *httptest.ResponseRecorder
		var wg sync.WaitGroup
		wg.Go(func() { waited = serve(t.Context()) })
		wg.Go(func() { abandoned = serve(gone) })
		synctest.Wait()

		cancel()
		synctest.Wait()
		if abandoned == nil || abandoned.Body.Len() != 0 {
			t.Fatalf("the caller that gave up while it waited was answered %v; want nothing", abandoned)
		}
		if waited != nil {
			t.Fatalf("a request counted with every place taken: %d", waited.Code)
		}

		release()
		wg.Wait()
		if waited.Code != http.StatusOK {
			t.Errorf("the request that waited was answered %d; want 200", waited.Code)
		}
	})
}

// A READ THAT PANICS IS COULD-NOT-TELL, recovered inside it, and kept by nobody.
func TestAStatisticsReadThatPanicsIsCouldNotTell(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{panics: true}
	a, _ := statsAPI(t, jobs)
	code, body := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	if code != http.StatusServiceUnavailable || codeOf(t, body) != api.CodeUnavailable {
		t.Fatalf("%d %s; want 503", code, body)
	}

	jobs.mu.Lock()
	jobs.panics = false
	jobs.mu.Unlock()
	if code, _ := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats"); code != http.StatusOK ||
		len(jobs.factReads()) != 2 {
		t.Errorf("%d after %d reads; want a fresh read answered", code, len(jobs.factReads()))
	}
}

// A CLOCK THAT WENT BACK serves no read from what is now its future, and a read nobody asked for
// in five minutes is read again.
func TestAStatisticsReadIsNotServedAcrossAClockThatWentBack(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{}
	a, advance := statsAPI(t, jobs)
	get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	advance(-10 * time.Second)
	get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	if n := len(jobs.factReads()); n != 2 {
		t.Errorf("after the clock went back: %d reads; want the window read again", n)
	}
}
