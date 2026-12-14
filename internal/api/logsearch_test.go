package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/webauth"
)

const searchPath = "/api/v1/logs/search"

// searchAPI is the API over jobs and their logs on the tests' clock.
func searchAPI(t *testing.T, jobs *fakeJobs, logs *fakeLogs) *api.API {
	t.Helper()

	a, err := api.New(jobs, nil, nil, nil, func() time.Time { return now }, api.WithJobLogs(logs))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}

	return a
}

func mustSearch(t *testing.T, a *api.API, target string) api.LogSearch {
	t.Helper()

	code, body := gotSearch(t, a, target)
	var s api.LogSearch
	if err := json.Unmarshal(body, &s); err != nil || code != http.StatusOK {
		t.Fatalf("%d %v %s", code, err, body)
	}

	return s
}

func found(lease string, line int64) api.FoundLine {
	return api.FoundLine{Lease: lease, Line: line, Level: "error", Step: 2, StepName: "Test", ReceivedAt: now.Add(-time.Hour)}
}

// A SEARCH IS OF THE CALLER'S JOBS AND NO OTHER'S: the reader is asked for the leases of the
// jobs they may see that started in the window, and nothing of another repository's job (its
// lines, their count, a bound its lines filled) reaches the answer. Asked for another
// repository by name, it searches nothing.
func TestASearchIsOfTheCallersJobsAlone(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{facts: []alloc.JobFact{
		fact(1, "acme/api", "small", time.Second, time.Minute),
		fact(2, "acme/secret", "small", time.Second, time.Minute),
		fact(3, "acme/api", "large", time.Second, time.Minute),
		fact(4, "", "small", time.Second, time.Minute),
	}}
	logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api", lease(2): "acme/secret", lease(3): "acme/api"},
		indexed: []api.FoundLine{found(lease(2), 9), found(lease(1), 7), found(lease(2), 8), found(lease(3), 4),
			found(lease(4), 1)},
		textOf: map[string]map[int64]string{lease(1): {7: "error: one"}, lease(3): {4: "error: three"},
			lease(2): {9: "secret", 8: "secret"}}}
	a := searchAPI(t, jobs, logs)

	s := mustSearch(t, a, searchPath+"?q=error")
	specs := logs.searched()
	if len(specs) != 1 || len(specs[0].Leases) != 2 || !specs[0].Leases[lease(1)] || !specs[0].Leases[lease(3)] {
		t.Fatalf("the reader was asked for %+v; want acme/api's two leases alone", specs)
	}
	if !specs[0].Since.Equal(now.Add(-24*time.Hour)) || specs[0].MaxHits != 50 || specs[0].MaxMatches != api.LogSearchMaxMatches {
		t.Errorf("the search was %+v; want the last day, 50 lines and the bound on matches", specs[0])
	}
	if s.Matches != 2 || s.Partial || s.AtLeast || s.MatchesInexact || len(s.Lines) != 2 {
		t.Fatalf("answered %+v; want acme/api's two lines, whole", s)
	}
	l := s.Lines[0]
	if l.Lease != lease(1) || l.Line != 7 || l.Repository != "acme/api" || l.Job != "build" || l.Text != "error: one" ||
		l.Unread != "" || l.Workflow != "acme/api/.github/workflows/ci.yml" || l.StepName != "Test" || l.Level != "error" {
		t.Errorf("the first line = %+v", l)
	}
	if s.Lines[1].Lease != lease(3) || s.Lines[1].Text != "error: three" {
		t.Errorf("the second line = %+v", s.Lines[1])
	}

	s = mustSearch(t, a, searchPath+"?q=error&repository=acme/secret")
	if specs := logs.searched(); len(specs) != 1 || s.Matches != 0 || len(s.Lines) != 0 || s.Partial {
		t.Errorf("asked for acme/secret by name: the reader was asked %d times and answered %+v; want it not "+
			"asked again and nothing, whole", len(specs), s)
	}
}

// A WINDOW, A LEVEL AND A LIMIT ARE PASSED AS ASKED, and the answer says where its bounds stopped
// it: a window holding more jobs than one read takes, the reader's own cut, or matches past the
// bound counted.
func TestASearchPassesWhatWasAskedAndSaysItsBounds(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{partial: true, scopedPartial: true, facts: []alloc.JobFact{fact(1, "acme/api", "small", time.Second, time.Minute)}}
	logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}, searchCut: true,
		indexed: []api.FoundLine{found(lease(1), 3), found(lease(1), 2), found(lease(1), 1)},
		textOf:  map[string]map[int64]string{lease(1): {1: "a", 2: "b", 3: "c"}}}
	a := searchAPI(t, jobs, logs)

	s := mustSearch(t, a, searchPath+"?q=error&window=7d&level=warning&limit=2")
	spec := logs.searched()[0]
	if !spec.Since.Equal(now.Add(-7*24*time.Hour)) || spec.Level != "warning" || spec.MaxHits != 2 || spec.Query != "error" {
		t.Errorf("the search was %+v; want the week, warnings, two lines and the query as given", spec)
	}
	if !s.Partial || len(s.Lines) != 2 || s.Matches != 3 || s.Window != "7d" {
		t.Errorf("answered %+v; want partial, two lines of three matches over 7d", s)
	}
	if reads := jobs.factReads(); len(reads) != 1 || !reads[0][0].Equal(now.Add(-7*24*time.Hour)) {
		t.Errorf("the jobs were read over %v; want the week's", reads)
	}

	// EACH CAUSE ALONE makes it partial.
	logs.searchCut = false
	jobs2 := &fakeJobs{facts: jobs.facts}
	s = mustSearch(t, searchAPI(t, jobs2, logs), searchPath+"?q=error")
	if s.Partial {
		t.Errorf("a whole window and a whole search answered partial")
	}
	logs.searchCut = true
	s = mustSearch(t, searchAPI(t, jobs2, logs), searchPath+"?q=error")
	if !s.Partial {
		t.Errorf("the reader's cut answered whole")
	}
	logs.searchCut = false
	s = mustSearch(t, searchAPI(t, &fakeJobs{partial: true, scopedPartial: true, facts: jobs.facts}, logs), searchPath+"?q=error")
	if !s.Partial {
		t.Errorf("a window holding more of the reader's jobs than one read takes answered whole")
	}
	// A WINDOW CUT BY OTHERS' JOBS ALONE IS NOT THE READER'S PARTIAL: their own jobs are read again
	// and were whole.
	s = mustSearch(t, searchAPI(t, &fakeJobs{partial: true, facts: jobs.facts}, logs), searchPath+"?q=error")
	if s.Partial {
		t.Errorf("a window cut by others' jobs alone answered the reader partial")
	}

	many := make([]api.FoundLine, api.LogSearchMaxMatches)
	for i := range many {
		many[i] = found(lease(1), int64(i))
	}
	logs.searchCut, logs.indexed = false, many
	s = mustSearch(t, searchAPI(t, jobs2, logs), searchPath+"?q=error&limit=1")
	if !s.AtLeast || s.Matches != api.LogSearchMaxMatches {
		t.Errorf("a count at its bound = %d, at least %t; want at least %d", s.Matches, s.AtLeast, api.LogSearchMaxMatches)
	}
}

// A LINE'S TEXT IS READ FROM ITS NODE, ONE READ A JOB WHERE ITS LINES LIE CLOSE, and a line not
// read says why, from a closed set: never a line that does not exist.
func TestASearchsLinesSayTheirTextOrWhyNot(t *testing.T) {
	t.Parallel()

	var facts []alloc.JobFact
	repo := map[string]string{}
	for n := 1; n <= 5; n++ {
		facts = append(facts, fact(n, "acme/api", "small", time.Second, time.Minute))
		repo[lease(n)] = "acme/api"
	}
	logs := &fakeLogs{repo: repo,
		indexed: []api.FoundLine{found(lease(1), 10), found(lease(1), 3), found(lease(1), 5000), found(lease(2), 1),
			found(lease(3), 1), found(lease(4), 1), found(lease(5), 1)},
		textOf:    map[string]map[int64]string{lease(1): {3: "three", 10: "ten", 5000: "far"}},
		awayOf:    map[string]bool{lease(2): true},
		notHeldOf: map[string]bool{lease(3): true},
		errOf:     map[string]bool{lease(4): true},
	}
	logs.textOf[lease(5)] = map[int64]string{}
	a := searchAPI(t, &fakeJobs{facts: facts}, logs)

	s := mustSearch(t, a, searchPath+"?q=error")
	got := map[string]string{}
	for _, l := range s.Lines {
		got[fmt.Sprintf("%s/%d", l.Lease[len(l.Lease)-1:], l.Line)] = l.Text + "|" + l.Unread
	}
	want := map[string]string{"1/10": "ten|", "1/3": "three|", "1/5000": "far|", "2/1": "|node_away",
		"3/1": "|not_held", "4/1": "|unreadable", "5/1": "|unreadable"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("line %s = %q; want %q", k, got[k], v)
		}
	}

	// A JOB'S LINES ARE ASKED BY NUMBER IN ONE READ, so its byte bound is spent on them alone.
	logs.mu.Lock()
	asked := slices.Clone(logs.askedAt[lease(1)])
	logs.mu.Unlock()
	if !slices.Equal(asked, []int64{3, 10, 5000}) {
		t.Errorf("lease 1's lines were asked as %v; want 3, 10 and 5000 in one read", asked)
	}
}

// A READER THAT ANSWERED A JOB NOT ASKED FOR SAID NOTHING TO BELIEVE: neither its lines nor its counts
// are answered, could-not-tell; and with a reader answering only what it was asked, a line whose job the
// caller may no longer see when its text is read is left out.
func TestASearchAnswersOnlyTheJobsItAskedFor(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{facts: []alloc.JobFact{fact(1, "acme/api", "small", time.Second, time.Minute),
		fact(3, "acme/api", "small", time.Second, time.Minute)}}
	// LEASE 4 IS ACME/API'S, SEEN BY THE CALLER, AND NOT AMONG THE JOBS SEARCHED: one that started
	// before the window, which its text's read would admit.
	logs := &fakeLogs{leak: true,
		repo:    map[string]string{lease(1): "acme/api", lease(2): "acme/secret", lease(3): "acme/other", lease(4): "acme/api"},
		indexed: []api.FoundLine{found(lease(2), 9), found(lease(1), 7), found(lease(3), 1), found(lease(4), 2)},
		textOf: map[string]map[int64]string{lease(1): {7: "mine"}, lease(2): {9: "secret"}, lease(3): {1: "moved"},
			lease(4): {2: "outside the window"}}}
	code, body := gotSearch(t, searchAPI(t, jobs, logs), searchPath+"?q=error")
	if code != http.StatusServiceUnavailable || strings.Contains(string(body), "secret") ||
		strings.Contains(string(body), "counts") {
		t.Errorf("a reader answering jobs not asked for = %d %s; want could-not-tell and nothing of it", code, body)
	}

	logs.mu.Lock()
	logs.leak = false
	logs.mu.Unlock()
	s := mustSearch(t, searchAPI(t, jobs, logs), searchPath+"?q=error")
	if len(s.Lines) != 1 || s.Lines[0].Lease != lease(1) || s.Lines[0].Text != "mine" {
		t.Errorf("answered %+v; want lease 1's line alone", s.Lines)
	}
	// A COUNT THAT MAY INCLUDE A DROPPED JOB'S MATCHES SAYS SO (#519): lease 3's job, moved out of the
	// caller's sight once its text was read, was counted and its line left out.
	if !s.MatchesInexact {
		t.Error("a count including a job dropped at its text's read was answered as an exact one")
	}
}

// COUNTS THAT ARE NOT THE MATCHES OVER THE WINDOW'S STRETCHES are could-not-tell: too few stretches, a
// negative count, or counts adding up to other than the matches.
func TestASearchsCountsThatAreNotItsMatchesAreCouldNotTell(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{facts: []alloc.JobFact{fact(1, "acme/api", "small", time.Second, time.Minute)}}
	for name, counts := range map[string][]int{
		"too few stretches": {1},
		"a negative count":  append(append([]int{-1, 2}, make([]int, 21)...), 0),
		"adding up wrong":   append([]int{5}, make([]int, 23)...),
		// MORE MATCHES THAN THE SEARCH'S BOUND, the counts adding up to them.
		"over the bound": append([]int{api.LogSearchMaxMatches + 1}, make([]int, 23)...),
		// HUGE COUNTS WRAPPING to look like the one match.
		"wrapping": append([]int{int(^uint(0) >> 1), int(^uint(0) >> 1), 3}, make([]int, 21)...),
	} {
		logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}, indexed: []api.FoundLine{found(lease(1), 1)},
			textOf: map[string]map[int64]string{lease(1): {}}, countsOverride: counts}
		if name == "over the bound" {
			logs.matchesOverride = api.LogSearchMaxMatches + 1
		}
		if code, body := gotSearch(t, searchAPI(t, jobs, logs), searchPath+"?q=error"); code != http.StatusServiceUnavailable {
			t.Errorf("%s: %d %s; want could-not-tell", name, code, body)
		}
	}
}

// A JOB'S TEXT NOT READ IN ITS TIME says so, and the answer comes within the search's own time
// to read text, whatever a node does.
func TestASearchsTextIsReadWithinItsTime(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		defer close(gate)
		var facts []alloc.JobFact
		repo := map[string]string{}
		var indexed []api.FoundLine
		text := map[string]map[int64]string{}
		gates := map[string]chan struct{}{}
		for n := 1; n <= 5; n++ {
			facts = append(facts, fact(n, "acme/api", "small", time.Second, time.Minute))
			repo[lease(n)] = "acme/api"
			indexed = append(indexed, found(lease(n), 1))
			text[lease(n)] = map[int64]string{1: "text"}
			if n > 1 {
				gates[lease(n)] = gate
			}
		}
		logs := &fakeLogs{repo: repo, indexed: indexed, textOf: text, textGate: gates}
		a, err := api.New(&fakeJobs{facts: facts}, nil, nil, nil, time.Now, api.WithJobLogs(logs))
		if err != nil {
			t.Fatalf("api.New: %v", err)
		}

		// ONE JOB ANSWERS AT ONCE; each held job is waited for 3s, until the 8s in all run out.
		start := time.Now()
		s := mustSearch(t, a, searchPath+"?q=error")
		if took := time.Since(start); took != 8*time.Second {
			t.Errorf("answered in %s; want the 8s the text is read for in all", took)
		}
		if s.Lines[0].Text != "text" {
			t.Errorf("the job that answered = %+v", s.Lines[0])
		}
		for _, l := range s.Lines[1:] {
			if l.Unread != "not_in_time" {
				t.Errorf("a held job's line = %+v; want not in time", l)
			}
		}
	})
}

// A QUERY THE INDEX CANNOT SEARCH IS THE CALLER'S TO CHANGE, in the reader's words; NO INDEX
// AND A READ THAT FAILED ARE COULD-NOT-TELL; and what is not understood is refused.
func TestASearchRefusesWhatItCannotAnswer(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{facts: []alloc.JobFact{fact(1, "acme/api", "small", time.Second, time.Minute)}}
	for _, c := range []struct {
		name   string
		err    error
		code   int
		reason string
	}{
		{"a short term", fmt.Errorf("%w: %q is under 3 characters", api.ErrLogQuery, "ab"), http.StatusBadRequest,
			`a query the log index cannot search: "ab" is under 3 characters`},
		{"no index", api.ErrLogIndexAbsent, http.StatusServiceUnavailable, "the jobs' logs could not be searched; try again"},
		{"a failed read", errors.New("disk"), http.StatusServiceUnavailable, "the jobs' logs could not be searched; try again"},
	} {
		logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}, searchErr: c.err}
		code, body := gotSearch(t, searchAPI(t, jobs, logs), searchPath+"?q=error")
		var e struct {
			Error struct{ Message string } `json:"error"`
		}
		if err := json.Unmarshal(body, &e); err != nil || code != c.code || e.Error.Message != c.reason {
			t.Errorf("%s answered %d %s; want %d %q", c.name, code, body, c.code, c.reason)
		}
	}

	// A QUERY THE READER REFUSES costs its caller no search of their minute.
	refusing := &fakeLogs{queryErr: fmt.Errorf("%w: only exclusions", api.ErrLogQuery)}
	fresh := &fakeJobs{facts: jobs.facts}
	a := searchAPI(t, fresh, refusing)
	for range 12 {
		if code, _ := gotSearch(t, a, searchPath+"?q=-error"); code != http.StatusBadRequest {
			t.Fatalf("a refused query answered %d; want 400", code)
		}
	}
	if len(refusing.searched()) != 0 || len(fresh.factReads()) != 0 {
		t.Errorf("a refused query searched %d times and read jobs %d times; want neither", len(refusing.searched()),
			len(fresh.factReads()))
	}
	refusing.queryErr = nil
	if code, _ := gotSearch(t, a, searchPath+"?q=error"); code != http.StatusOK {
		t.Errorf("a search after twelve refused queries answered %d; want 200", code)
	}

	a = searchAPI(t, jobs, &fakeLogs{})
	for _, q := range []string{"", "?q=", "?q=%20%20", "?q=error&window=30d", "?q=error&level=fatal", "?q=error&limit=0",
		"?q=error&limit=101", "?q=error&repository=acme", "?q=error&tier=small", "?q=a&q=b",
		"?q=" + strings.Repeat("a", 257)} {
		if code, body := gotSearch(t, a, searchPath+q); code != http.StatusBadRequest {
			t.Errorf("%q answered %d %s; want 400", q, code, body)
		}
	}

	if code, _ := gotSearch(t, searchAPI(t, &fakeJobs{factsErr: errors.New("ledger")}, &fakeLogs{}),
		searchPath+"?q=error"); code != http.StatusServiceUnavailable {
		t.Errorf("jobs that could not be read answered %d; want 503", code)
	}

	noLogs, err := api.New(jobs, nil, nil, nil, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := gotSearch(t, noLogs, searchPath+"?q=error"); code != http.StatusNotImplemented {
		t.Errorf("a control plane keeping no log answered %d; want 501", code)
	}
}

// A PERSON SEARCHES AT MOST TEN TIMES A MINUTE, AND ONE AT A TIME, apart from their other reads.
func TestASearchIsBoundedForEachPerson(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{facts: []alloc.JobFact{fact(1, "acme/api", "small", time.Second, time.Minute)}}
	logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}}
	a := searchAPI(t, jobs, logs)
	for i := range 10 {
		if code, body := gotSearch(t, a, searchPath+"?q=error"); code != http.StatusOK {
			t.Fatalf("search %d answered %d %s", i+1, code, body)
		}
	}
	if code, _ := gotSearch(t, a, searchPath+"?q=error"); code != http.StatusTooManyRequests {
		t.Errorf("the eleventh search answered %d; want 429", code)
	}
	if code, _ := get(t, a, grantFor(t, "acme/api"), "/api/v1/jobs/stats", "/api/v1/jobs/stats"); code != http.StatusOK {
		t.Errorf("the statistics after ten searches answered %d; want them apart", code)
	}

	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}, searchGate: gate}
		a, err := api.New(jobs, nil, nil, nil, time.Now, api.WithJobLogs(logs))
		if err != nil {
			t.Fatalf("api.New: %v", err)
		}

		var first int
		var wg sync.WaitGroup
		wg.Go(func() { first, _ = gotSearch(t, a, searchPath+"?q=error") })
		synctest.Wait()
		if code, _ := gotSearch(t, a, searchPath+"?q=error"); code != http.StatusTooManyRequests {
			t.Errorf("a second search while one runs answered %d; want 429", code)
		}
		close(gate)
		wg.Wait()
		if first != http.StatusOK {
			t.Errorf("the first search answered %d", first)
		}
	})
}

// A CALLER WHO LEAVES while their search runs is answered nothing.
func TestASearchsCallerGoneIsAnsweredNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		defer close(gate)
		jobs := &fakeJobs{facts: []alloc.JobFact{fact(1, "acme/api", "small", time.Second, time.Minute)}}
		logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}, searchGate: gate}
		a, err := api.New(jobs, nil, nil, nil, time.Now, api.WithJobLogs(logs))
		if err != nil {
			t.Fatalf("api.New: %v", err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		rec := httptest.NewRecorder()
		var wg sync.WaitGroup
		wg.Go(func() {
			req := httptest.NewRequestWithContext(webauth.WithGrant(ctx, grantFor(t, "acme/api")), http.MethodGet,
				searchPath+"?q=error", http.NoBody)
			a.ServeHTTP(rec, req)
		})
		synctest.Wait()
		cancel()
		wg.Wait()
		if rec.Body.Len() != 0 {
			t.Errorf("the caller that left was answered %d %s", rec.Code, rec.Body)
		}
	})
}

// gotSearch is a search by a person who sees acme/api.
func gotSearch(t *testing.T, a *api.API, target string) (int, []byte) {
	t.Helper()

	return get(t, a, grantFor(t, "acme/api"), searchPath, target)
}

// A SEARCH WITH NO JOB THE CALLER MAY SEE IS EMPTY AND WHOLE, and the index is not asked: whether
// it is partial is never the index's word about other jobs' days.
func TestASearchWithNoJobTheCallerMaySeeIsEmptyAndWhole(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{facts: []alloc.JobFact{fact(1, "globex/secret", "small", time.Second, time.Minute)}}
	logs := &fakeLogs{repo: map[string]string{lease(1): "globex/secret"}, searchCut: true}
	a := searchAPI(t, jobs, logs)

	s := mustSearch(t, a, searchPath+"?q=error")
	if s.Partial || s.Matches != 0 || len(s.Lines) != 0 {
		t.Errorf("answered %+v; want empty and whole", s)
	}
	if n := len(logs.searched()); n != 0 {
		t.Errorf("the index was searched %d times for a caller who may see no job", n)
	}
}

// A COUNT A JOB ADMITTED BY ITS NAME CONTRIBUTED TO IS NO EXACT ONE (#519): a fleet viewer's search over a
// job not proved, whose line is answered, says its count may include what it can no longer see; the same
// search over the job proved says nothing of the kind.
func TestACountAJobAdmittedByItsNameContributedToIsNoExactOne(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		admission alloc.JobRepository
		inexact   bool
	}{{unproved("acme/api"), true}, {provedJob("acme/api"), false}} {
		f := fact(1, "acme/api", "small", time.Second, time.Minute)
		f.Admission = tc.admission
		logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"},
			admission: map[string]alloc.JobRepository{lease(1): tc.admission},
			indexed:   []api.FoundLine{found(lease(1), 1)},
			textOf:    map[string]map[int64]string{lease(1): {1: "one"}}}
		a, err := api.New(&fakeJobs{facts: []alloc.JobFact{f}}, nil, nil, nil, func() time.Time { return now },
			api.WithJobLogs(logs), api.WithFleet(&fakeFleet{}, func(id int64) bool { return id == 77 }, false))
		if err != nil {
			t.Fatal(err)
		}
		g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
			Subject: "octocat", SubjectID: "77", SessionID: lease(993)}, testScope(nil, []string{"acme/api"}),
			now.Add(time.Hour))
		t.Cleanup(g.End)

		code, body := get(t, a, g, searchPath, searchPath+"?q=error")
		var got api.LogSearch
		if err := json.Unmarshal(body, &got); err != nil || code != http.StatusOK || len(got.Lines) != 1 {
			t.Fatalf("a fleet viewer's search: %d %v %s", code, err, body)
		}
		if got.MatchesInexact != tc.inexact {
			t.Errorf("a job admitted by %+v: matches_inexact %t; want %t", tc.admission, got.MatchesInexact, tc.inexact)
		}
	}
}

// A SEARCH COUNTS ITS MATCHES BY STRETCH (#519): a day in hours, each match in the hour it reached the
// control plane, one after the window's end in the last, the counts adding up to the matches; a week in
// six hours; a search of no job the caller may see as every stretch empty, never none.
func TestASearchCountsItsMatchesByStretch(t *testing.T) {
	t.Parallel()

	since := now.Add(-24 * time.Hour)
	at := func(l string, line int64, received time.Time) api.FoundLine {
		f := found(l, line)
		f.ReceivedAt = received

		return f
	}
	jobs := &fakeJobs{facts: []alloc.JobFact{fact(1, "acme/api", "small", time.Second, time.Minute)}}
	logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"},
		indexed: []api.FoundLine{at(lease(1), 1, since.Add(10*time.Minute)), at(lease(1), 2, since.Add(50*time.Minute)),
			at(lease(1), 3, since.Add(5*time.Hour+time.Second)), at(lease(1), 4, now.Add(time.Minute))},
		textOf: map[string]map[int64]string{lease(1): {}}}
	a := searchAPI(t, jobs, logs)

	day := mustSearch(t, a, searchPath+"?q=error")
	h := day.Histogram
	if h.BucketMillis != time.Hour.Milliseconds() || len(h.Counts) != 24 {
		t.Fatalf("a day's histogram = %d stretches of %dms; want 24 hours", len(h.Counts), h.BucketMillis)
	}
	sum := 0
	for _, c := range h.Counts {
		sum += c
	}
	if h.Counts[0] != 2 || h.Counts[5] != 1 || h.Counts[23] != 1 || sum != day.Matches {
		t.Errorf("counts = %v (sum %d, matches %d); want 2 in the first hour, 1 in the sixth, 1 in the last", h.Counts,
			sum, day.Matches)
	}
	// TO THE NANOSECOND, so a client places a line in the stretch the search counted it in.
	if day.Since != since.Format(time.RFC3339Nano) {
		t.Errorf("since = %s; want %s", day.Since, since.Format(time.RFC3339Nano))
	}
	if specs := logs.searched(); specs[0].Bucket != time.Hour || !specs[0].Until.Equal(now) {
		t.Errorf("the reader was asked for stretches of %v until %v; want hours until now", specs[0].Bucket, specs[0].Until)
	}

	week := mustSearch(t, a, searchPath+"?q=error&window=7d")
	if week.Histogram.BucketMillis != (6*time.Hour).Milliseconds() || len(week.Histogram.Counts) != 28 {
		t.Errorf("a week's histogram = %d stretches of %dms; want 28 of six hours", len(week.Histogram.Counts),
			week.Histogram.BucketMillis)
	}

	none := mustSearch(t, searchAPI(t, &fakeJobs{}, &fakeLogs{}), searchPath+"?q=error")
	if len(none.Histogram.Counts) != 24 || none.Histogram.Counts[0] != 0 {
		t.Errorf("a search of no job = %+v; want 24 empty hours", none.Histogram)
	}
}

// A SEARCH SAYS ITS TIMES TO THE NANOSECOND (#519), so a client places a line in the stretch the search
// counted it in: a window that began 123456789ns past a second says so at both ends, and a line that
// reached the control plane a nanosecond before its first hour ended is in that hour and says its time
// to the nanosecond.
func TestASearchSaysItsTimesToTheNanosecond(t *testing.T) {
	t.Parallel()

	clock := now.Add(123456789 * time.Nanosecond)
	since := clock.Add(-24 * time.Hour)
	hit := found(lease(1), 1)
	hit.ReceivedAt = since.Add(time.Hour - time.Nanosecond)
	jobs := &fakeJobs{facts: []alloc.JobFact{fact(1, "acme/api", "small", time.Second, time.Minute)}}
	logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}, indexed: []api.FoundLine{hit},
		textOf: map[string]map[int64]string{lease(1): {}}}
	a, err := api.New(jobs, nil, nil, nil, func() time.Time { return clock }, api.WithJobLogs(logs))
	if err != nil {
		t.Fatal(err)
	}
	s := mustSearch(t, a, searchPath+"?q=error")
	if s.Since != since.Format(time.RFC3339Nano) || s.Until != clock.Format(time.RFC3339Nano) ||
		!strings.HasSuffix(s.Since, ".123456789Z") {
		t.Errorf("window = %s to %s; want %s to %s", s.Since, s.Until, since.Format(time.RFC3339Nano),
			clock.Format(time.RFC3339Nano))
	}
	if len(s.Lines) != 1 || s.Lines[0].ReceivedAt != hit.ReceivedAt.UTC().Format(time.RFC3339Nano) ||
		!strings.HasSuffix(s.Lines[0].ReceivedAt, ".123456788Z") {
		t.Errorf("lines = %+v; want the line received at %s", s.Lines, hit.ReceivedAt.UTC().Format(time.RFC3339Nano))
	}
	if s.Histogram.Counts[0] != 1 {
		t.Errorf("counts = %v; want the line in the first hour", s.Histogram.Counts)
	}
}
