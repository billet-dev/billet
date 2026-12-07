package api_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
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
	// Measured: 2 vCPUs for a minute, and 60 s of CPU used in it; and 2 for a minute with 30 s.
	facts[0].Usage = &alloc.JobUsage{WindowMillis: 60_000, CPUUserMicros: 50_000_000, CPUSystemMicros: 10_000_000}
	facts[1].Usage = &alloc.JobUsage{WindowMillis: 60_000, CPUUserMicros: 30_000_000}
	// A report that did not measure CPU is not idle.
	facts[2].Usage = &alloc.JobUsage{WindowMillis: 60_000, Unmeasured: []string{alloc.UsageCPU}}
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
	if want := 2 * 55.0 / 60; small.VCPUHours < want-1e-9 || small.VCPUHours > want+1e-9 {
		t.Errorf("small's vCPU-hours = %v; want %v", small.VCPUHours, want)
	}
	if small.CPUMeasured != 2 || small.CPUUsed == nil || *small.CPUUsed != 0.375 {
		t.Errorf("small's CPU = %v over %d jobs; want 90 s of 240 s charged, 0.375, over 2", small.CPUUsed, small.CPUMeasured)
	}
	if large.Jobs != 1 || large.Run.Count != 0 || large.Run.P50Millis != nil || large.CPUUsed != nil || large.CPUMeasured != 0 {
		t.Errorf("large = %+v; want one job, no run and nothing measured", large)
	}

	var raw struct {
		Tiers []map[string]json.RawMessage `json:"tiers"`
	}
	if err := json.Unmarshal(body, &raw); err != nil || string(raw.Tiers[0]["cpu_used"]) != "null" {
		t.Errorf("large's cpu_used is %s; want null, never a zero", raw.Tiers[0]["cpu_used"])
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
	facts = append(facts, other, unrun)

	a, _ := statsAPI(t, &fakeJobs{facts: facts})
	code, body := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	s := statsOf(t, code, body)

	var names []string
	for _, w := range s.SlowestWorkflows {
		names = append(names, strings.TrimPrefix(w.Workflow, "acme/api/.github/workflows/"))
	}
	if strings.Join(names, ",") != "w01.yml,w12.yml,w11.yml,w10.yml,w09.yml,w08.yml,w07.yml,w06.yml,w05.yml,w04.yml" {
		t.Errorf("slowest = %v; want w01 (its two refs, 30 min at p90) then w12 down to w04", names)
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

	jobs := &fakeJobs{partial: true, facts: []alloc.JobFact{fact(1, "acme/api", "small", 0, time.Minute),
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

	g := grantFor(t, "acme/api")
	for i := range 30 {
		if code, body := get(t, a, g, "/api/v1/jobs/stats", "/api/v1/jobs/stats"); code != http.StatusOK {
			t.Fatalf("request %d: %d %s", i+1, code, body)
		}
	}
	code, body := get(t, a, g, "/api/v1/jobs/stats", "/api/v1/jobs/stats")
	if code != http.StatusTooManyRequests || codeOf(t, body) != api.CodeTooManyRequests {
		t.Errorf("the 31st request in a minute: %d %s; want 429", code, body)
	}
}
