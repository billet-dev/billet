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
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/webauth"
)

// fakeLogs is a job's log as the API reads it: chunks and lines for jobs of a repository,
// admitted as the edge's reader admits them, before anything of the log is read.
type fakeLogs struct {
	mu   sync.Mutex
	repo map[string]string
	// admission is what a lease's log is admitted by, where a test sets it, else provedJob of
	// its repo.
	admission map[string]alloc.JobRepository
	chunks    []api.LogChunk
	cut       bool
	lines     api.JobLogLines
	err       error
	gate      chan struct{}
	// chunkGate, when set, holds every Chunks until it is closed.
	chunkGate chan struct{}
	// read counts the reads past admission; asked the ranges Lines was asked.
	read  int
	asked [][2]int64
	// indexed is every line the fake index holds, newest first; a search finds those of its
	// leases and no other, with searchCut, or searchErr, and searches the specs it was given.
	// textOf answers Lines by lease where set, else lines; awayOf, notHeldOf and errOf say a
	// lease's node is away, keeps no log, or could not be read.
	indexed    []api.FoundLine
	searchCut  bool
	searchErr  error
	searchGate chan struct{}
	searches   []api.LogSearchSpec
	textOf     map[string]map[int64]string
	awayOf     map[string]bool
	notHeldOf  map[string]bool
	errOf      map[string]bool
	textGate   map[string]chan struct{}
	// leak answers a search every lease's lines, asked for or not; queryErr refuses every
	// query; askedAt is the lines LinesAt was asked, by lease.
	leak     bool
	queryErr error
	// countsOverride and matchesOverride, where set, are the counts and the matches Search answers
	// in place of its own.
	countsOverride  []int
	matchesOverride int
	askedAt         map[string][]int64
}

func (f *fakeLogs) CheckQuery(string) error { return f.queryErr }

func (f *fakeLogs) LinesAt(ctx context.Context, lease string, admit func(alloc.JobRepository) bool, lines []int64,
) (api.JobLogLines, error) {
	f.mu.Lock()
	if f.askedAt == nil {
		f.askedAt = map[string][]int64{}
	}
	f.askedAt[lease] = append(f.askedAt[lease], lines...)
	f.mu.Unlock()

	out := api.JobLogLines{Held: true}
	for _, n := range lines {
		got, err := f.Lines(ctx, lease, admit, n, n)
		if err != nil {
			return api.JobLogLines{}, err
		}
		if !got.Held {
			return got, nil
		}
		out.Lines = append(out.Lines, got.Lines...)
	}

	return out, nil
}

func (f *fakeLogs) Search(ctx context.Context, spec api.LogSearchSpec) (api.LogSearchFound, error) {
	f.mu.Lock()
	f.searches = append(f.searches, spec)
	gate := f.searchGate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return api.LogSearchFound{}, ctx.Err()
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.searchErr != nil {
		return api.LogSearchFound{}, f.searchErr
	}

	found := api.LogSearchFound{Cut: f.searchCut, Counts: make([]int, spec.Buckets())}
	for _, l := range f.indexed {
		if !spec.Leases[l.Lease] && !f.leak {
			continue
		}
		found.Matches++
		spec.Count(found.Counts, l.ReceivedAt)
		if len(found.Hits) < spec.MaxHits {
			found.Hits = append(found.Hits, l)
		}
	}
	if f.countsOverride != nil {
		found.Counts = f.countsOverride
	}
	if f.matchesOverride != 0 {
		found.Matches = f.matchesOverride
	}

	return found, nil
}

func (f *fakeLogs) searched() []api.LogSearchSpec {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]api.LogSearchSpec(nil), f.searches...)
}

func (f *fakeLogs) admit(lease string, admit func(alloc.JobRepository) bool) error {
	repo, ok := f.repo[lease]
	switch {
	case !ok:
		return alloc.ErrLeaseNotFound
	case !admit(f.admissionOf(lease, repo)):
		return jobrecord.ErrNotAdmitted
	}

	return nil
}

// admissionOf is what a lease's log is admitted by.
func (f *fakeLogs) admissionOf(lease, repo string) alloc.JobRepository {
	if a, ok := f.admission[lease]; ok {
		return a
	}

	return provedJob(repo)
}

// admissionNow is a lease's row as the fake holds it, for the jobs fake's Admission.
func (f *fakeLogs) admissionNow(lease string) (alloc.JobRepository, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	repo, ok := f.repo[lease]
	if !ok {
		return alloc.JobRepository{}, false
	}

	return f.admissionOf(lease, repo), true
}

func (f *fakeLogs) Admit(_ context.Context, lease string, admit func(alloc.JobRepository) bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.admit(lease, admit)
}

func (f *fakeLogs) Chunks(_ context.Context, lease string, admit func(alloc.JobRepository) bool) ([]api.LogChunk, bool, error) {
	f.mu.Lock()
	gate := f.chunkGate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.admit(lease, admit); err != nil {
		return nil, false, err
	}
	f.read++
	if f.err != nil {
		return nil, false, f.err
	}

	return f.chunks, f.cut, nil
}

func (f *fakeLogs) Lines(ctx context.Context, lease string, admit func(alloc.JobRepository) bool, first, last int64,
) (api.JobLogLines, error) {
	f.mu.Lock()
	if err := f.admit(lease, admit); err != nil {
		f.mu.Unlock()

		return api.JobLogLines{}, err
	}
	f.read++
	f.asked = append(f.asked, [2]int64{first, last})
	gate, lines, err := f.gate, f.lines, f.err
	if g, ok := f.textGate[lease]; ok {
		gate = g
	}
	switch {
	case f.awayOf[lease]:
		err = api.ErrLogNodeAway
	case f.errOf[lease]:
		err = errors.New("the node answered nothing a reader can read")
	case f.notHeldOf[lease]:
		lines = api.JobLogLines{Held: false}
	case f.textOf[lease] != nil:
		lines = api.JobLogLines{Held: true}
		for n := first; n <= last; n++ {
			if t, ok := f.textOf[lease][n]; ok {
				lines.Lines = append(lines.Lines, api.JobLogLine{Line: n, Text: t})
			}
		}
	}
	f.mu.Unlock()

	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return api.JobLogLines{}, ctx.Err()
		}
	}

	return lines, err
}

func (f *fakeLogs) reads() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.read
}

func logsAPI(t *testing.T, logs api.JobLogs) *api.API {
	t.Helper()

	return logsAPIOf(t, logs, &fakeJobs{})
}

// logsAPIOf is logsAPI over jobs, whose rows are the logs fake's where jobs holds none.
func logsAPIOf(t *testing.T, logs api.JobLogs, jobs *fakeJobs) *api.API {
	t.Helper()

	opts := []api.Option{}
	if logs != nil {
		opts = append(opts, api.WithJobLogs(logs))
	}
	if f, ok := logs.(*fakeLogs); ok {
		jobs.admissionFrom = f.admissionNow
	}
	a, err := api.New(jobs, nil, nil, nil, func() time.Time { return now }, opts...)
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}

	return a
}

// A JOB'S LOG IS ANSWERED ONLY TO WHO MAY SEE THE JOB, as its record is: another
// repository's job, an unknown lease and a name that is no lease all answer as a job that
// does not exist, and nothing of the log is read for any of them.
func TestAJobsLogIsAnsweredOnlyToWhoMaySeeIt(t *testing.T) {
	t.Parallel()

	logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api", lease(2): "acme/secret"},
		chunks: []api.LogChunk{{FirstLine: 0, Lines: 3}}}
	a := logsAPI(t, logs)
	g := grantFor(t, "acme/api")

	for _, l := range []string{lease(2), lease(3), "not-a-lease"} {
		for _, target := range []string{"/api/v1/jobs/" + l + "/logs", "/api/v1/jobs/" + l + "/logs/lines?first=0&last=9"} {
			pattern := "/api/v1/jobs/{lease}/logs"
			if strings.Contains(target, "/lines") {
				pattern += "/lines"
			}
			code, body := get(t, a, g, pattern, target)
			if code != http.StatusNotFound || codeOf(t, body) != api.CodeNotFound {
				t.Errorf("%s: %d %s; want 404", target, code, body)
			}
		}
	}
	if n := logs.reads(); n != 0 {
		t.Errorf("%d reads of a log the caller may not see; want none", n)
	}

	code, body := get(t, a, g, "/api/v1/jobs/{lease}/logs", "/api/v1/jobs/"+lease(1)+"/logs")
	if code != http.StatusOK || logs.reads() != 1 {
		t.Errorf("acme/api's own job: %d %s", code, body)
	}
}

// A JOB'S STEPS ARE ITS CHUNKS GROUPED BY STEP, in the order of their first lines, each named
// by the first chunk that gave a name, under the notice that the job wrote them; a cut index
// says so.
func TestAJobsStepsAreItsChunksByStep(t *testing.T) {
	t.Parallel()

	logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}, cut: true, chunks: []api.LogChunk{
		{FirstLine: 0, Lines: 4, Step: 0},
		{FirstLine: 4, Lines: 10, Step: 1},
		{FirstLine: 14, Lines: 5, Step: 1, StepName: "Run tests"},
		{FirstLine: 19, Lines: 2, Step: 2, StepName: "Upload"},
		{FirstLine: 21, Lines: 1, Step: 1, StepName: "Run tests again"},
	}}
	code, body := get(t, logsAPI(t, logs), grantFor(t, "acme/api"), "/api/v1/jobs/{lease}/logs",
		"/api/v1/jobs/"+lease(1)+"/logs")

	var got api.JobLog
	if err := json.Unmarshal(body, &got); err != nil || code != http.StatusOK {
		t.Fatalf("%d %v %s", code, err, body)
	}

	want := []api.JobLogStep{{Step: 0, FirstLine: 0, LastLine: 3, Lines: 4, Ranges: []api.LogRange{{First: 0, Last: 3}}},
		{Step: 1, Name: "Run tests", FirstLine: 4, LastLine: 21, Lines: 16,
			Ranges: []api.LogRange{{First: 4, Last: 18}, {First: 21, Last: 21}}},
		{Step: 2, Name: "Upload", FirstLine: 19, LastLine: 20, Lines: 2, Ranges: []api.LogRange{{First: 19, Last: 20}}}}
	if fmt.Sprintf("%+v", got.Steps) != fmt.Sprintf("%+v", want) {
		t.Errorf("steps = %+v\nwant    %+v", got.Steps, want)
	}
	if !got.Cut || got.Incomplete || got.Notice != api.LogNotice {
		t.Errorf("cut %v, incomplete %v, notice %q; want the cut said, nothing missing, under the log's notice",
			got.Cut, got.Incomplete, got.Notice)
	}
}

// A LOG THE INDEX HOLDS ONLY PART OF SAYS SO: its first lines gone, or a gap between two
// chunks, which a day removed from the index leaves; a log with none held is no steps.
func TestALogTheIndexHoldsOnlyPartOfSaysSo(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		chunks     []api.LogChunk
		incomplete bool
	}{
		"its first lines gone": {[]api.LogChunk{{FirstLine: 10, Lines: 2}}, true},
		"a gap between chunks": {[]api.LogChunk{{FirstLine: 0, Lines: 2}, {FirstLine: 5, Lines: 1, Step: 1}}, true},
		"whole":                {[]api.LogChunk{{FirstLine: 0, Lines: 2}, {FirstLine: 2, Lines: 1, Step: 1}}, false},
		"none held":            {nil, false},
	} {
		logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}, chunks: tc.chunks}
		code, body := get(t, logsAPI(t, logs), grantFor(t, "acme/api"), "/api/v1/jobs/{lease}/logs",
			"/api/v1/jobs/"+lease(1)+"/logs")
		var got api.JobLog
		if err := json.Unmarshal(body, &got); err != nil || code != http.StatusOK {
			t.Fatalf("%s: %d %v %s", name, code, err, body)
		}
		if got.Incomplete != tc.incomplete || got.Steps == nil {
			t.Errorf("%s: incomplete %v, steps %v; want %v", name, got.Incomplete, got.Steps, tc.incomplete)
		}
	}
}

// LINES ARE READ FROM THE JOB'S NODE FOR THE RANGE ASKED, at most 2,048 of them, under the
// notice; a node that holds nothing of the job says so; one that cannot be asked, or a read
// that failed, is could-not-tell, quoting nothing of why.
func TestAJobsLinesAreReadFromItsNode(t *testing.T) {
	t.Parallel()

	at := int64(1_764_000_000_000)
	logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}, lines: api.JobLogLines{Held: true, Cut: true,
		Unreadable: 1, Lines: []api.JobLogLine{{Line: 5, AtMillis: &at, Text: "\x1b[31mFAIL\x1b[0m <b>x</b>"},
			{Line: 6, Text: "no stamp"}}}}
	a := logsAPI(t, logs)
	g := grantFor(t, "acme/api")
	target := "/api/v1/jobs/" + lease(1) + "/logs/lines"
	pattern := "/api/v1/jobs/{lease}/logs/lines"

	code, body := get(t, a, g, pattern, target+"?first=5&last=2052")
	var got api.JobLogLines
	if err := json.Unmarshal(body, &got); err != nil || code != http.StatusOK {
		t.Fatalf("%d %v %s", code, err, body)
	}
	if len(logs.asked) != 1 || logs.asked[0] != [2]int64{5, 2052} {
		t.Errorf("asked %v; want lines 5 to 2052", logs.asked)
	}
	if got.Notice != api.LogNotice || !got.Held || !got.Cut || got.Unreadable != 1 || len(got.Lines) != 2 ||
		got.Lines[0].Text != "\x1b[31mFAIL\x1b[0m <b>x</b>" || *got.Lines[0].AtMillis != at || got.Lines[1].AtMillis != nil {
		t.Errorf("lines = %+v", got)
	}

	for _, q := range []string{"", "?first=1", "?last=1", "?first=-1&last=1", "?first=2&last=1", "?first=0&last=2048",
		"?first=0&last=1&first=0", "?first=0&last=1&tail=1", "?first=a&last=1"} {
		if code, body := get(t, a, g, pattern, target+q); code != http.StatusBadRequest {
			t.Errorf("%q: %d %s; want 400", q, code, body)
		}
	}
	if len(logs.asked) != 1 {
		t.Errorf("a refused range asked the node: %v", logs.asked)
	}

	logs.mu.Lock()
	logs.lines = api.JobLogLines{}
	logs.mu.Unlock()
	code, body = get(t, a, g, pattern, target+"?first=0&last=0")
	if err := json.Unmarshal(body, &got); err != nil || code != http.StatusOK || got.Held || got.Lines == nil {
		t.Errorf("a node holding nothing: %d %s; want held false and no lines, said", code, body)
	}

	for err, words := range map[error]string{
		api.ErrLogNodeAway:                    "cannot be asked for its log now",
		errors.New("the node said disk full"): "could not be read",
	} {
		logs.mu.Lock()
		logs.err = err
		logs.mu.Unlock()
		code, body := get(t, a, g, pattern, target+"?first=0&last=0")
		if code != http.StatusServiceUnavailable || !strings.Contains(string(body), words) ||
			strings.Contains(string(body), "disk") {
			t.Errorf("%v: %d %s; want 503 saying %q and quoting nothing of the node", err, code, body, words)
		}
	}
}

// A CONTROL PLANE THAT READS NO LOG SAYS SO, and a person reads at most 120 times a minute.
func TestJobsLogsAreOfferedAndBounded(t *testing.T) {
	t.Parallel()

	for _, target := range []string{"/logs", "/logs?x=1", "/logs/lines", "/logs/lines?first=a"} {
		pattern := "/api/v1/jobs/{lease}" + strings.Split(target, "?")[0]
		code, body := get(t, logsAPI(t, nil), grantFor(t, "acme/api"), pattern, "/api/v1/jobs/"+lease(1)+target)
		if code != http.StatusNotImplemented || codeOf(t, body) != api.CodeNotOffered {
			t.Errorf("no reader, %s: %d %s; want 501 whatever was asked", target, code, body)
		}
	}

	logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}}
	a := logsAPI(t, logs)
	g := grantFor(t, "acme/api")
	for i := range 120 {
		if code, body := get(t, a, g, "/api/v1/jobs/{lease}/logs", "/api/v1/jobs/"+lease(1)+"/logs"); code != http.StatusOK {
			t.Fatalf("read %d: %d %s", i+1, code, body)
		}
	}
	code, body := get(t, a, g, "/api/v1/jobs/{lease}/logs/lines", "/api/v1/jobs/"+lease(1)+"/logs/lines?first=0&last=0")
	if code != http.StatusTooManyRequests || codeOf(t, body) != api.CodeTooManyRequests {
		t.Errorf("the 121st read in a minute, of its lines: %d %s; want 429, one count for both", code, body)
	}
}

// A TOKEN APPROVED FOR WORKSPACES, AND A REQUEST WITH NO GRANT, READ NO JOB'S LOG.
func TestAWorkspaceTokenReadsNoJobsLog(t *testing.T) {
	t.Parallel()

	logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}}
	a := logsAPI(t, logs)
	tok := webauth.NewTokenGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "octocat", SubjectID: "1001", TokenID: "t"}, "https://billet.example.com/api/v1", nil, now.Add(time.Hour))
	t.Cleanup(tok.End)

	for _, target := range []string{"/logs", "/logs/lines?first=0&last=0"} {
		pattern := "/api/v1/jobs/{lease}" + strings.Split(target, "?")[0]
		if code, body := get(t, a, tok, pattern, "/api/v1/jobs/"+lease(1)+target); code != http.StatusForbidden {
			t.Errorf("a token, %s: %d %s; want 403", target, code, body)
		}

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/jobs/"+lease(1)+target, http.NoBody)
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("no grant, %s: %d", target, rec.Code)
		}
	}
	if n := logs.reads(); n != 0 {
		t.Errorf("%d reads for a token or no grant; want none", n)
	}
}

// ONE PERSON HOLDS AT MOST TWO OF THE PLACES THAT ASK NODES, a third read waits for neither
// longer than its bound and is said busy, another person's read takes a place, and a job the
// caller may not see is refused before it waits for one.
func TestAPersonHoldsAtMostTwoNodeReads(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		repos := map[string]string{lease(9): "acme/secret"}
		for i := range 4 {
			repos[lease(i)] = "acme/api"
		}
		logs := &fakeLogs{repo: repos, gate: make(chan struct{}), lines: api.JobLogLines{Held: true}}
		a := logsAPI(t, logs)
		person := func(id string) *webauth.Grant {
			g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
				Subject: "p" + id, SubjectID: id}, testScope(nil, []string{"acme/api"}), now.Add(time.Hour))
			t.Cleanup(g.End)

			return g
		}
		serve := func(g *webauth.Grant, l string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(webauth.WithGrant(t.Context(), g), http.MethodGet,
				"/api/v1/jobs/"+l+"/logs/lines?first=0&last=0", http.NoBody)
			a.ServeHTTP(rec, req)

			return rec
		}

		mona, hubot := person("1"), person("2")
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Go(func() { serve(mona, lease(i)) })
		}
		synctest.Wait()

		start := time.Now()
		third := serve(mona, lease(2))
		if third.Code != http.StatusTooManyRequests || !strings.Contains(third.Body.String(), "you have two reads") ||
			time.Since(start) != 0 {
			t.Errorf("mona's third read: %d %s after %v; want 429, her own share, at once", third.Code, third.Body,
				time.Since(start))
		}

		var other *httptest.ResponseRecorder
		wg.Go(func() { other = serve(hubot, lease(3)) })
		synctest.Wait()
		if n := logs.reads(); n != 3 {
			t.Errorf("%d reads asked nodes; want mona's two and hubot's one", n)
		}

		if blind := serve(hubot, lease(9)); blind.Code != http.StatusNotFound {
			t.Errorf("a job hubot may not see: %d; want 404 before any place is waited for", blind.Code)
		}

		close(logs.gate)
		wg.Wait()
		if other.Code != http.StatusOK {
			t.Errorf("hubot's read: %d; want 200", other.Code)
		}
	})
}

// A NODE THAT DOES NOT ANSWER IS WAITED FOR THIRTY SECONDS, then could-not-tell.
func TestALogReadWaitsForItsNodeThirtySeconds(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}, gate: make(chan struct{})}
		a := logsAPI(t, logs)

		start := time.Now()
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(webauth.WithGrant(t.Context(), grantFor(t, "acme/api")), http.MethodGet,
			"/api/v1/jobs/"+lease(1)+"/logs/lines?first=0&last=0", http.NoBody)
		a.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable || time.Since(start) != 30*time.Second {
			t.Errorf("%d after %v; want 503 after 30s", rec.Code, time.Since(start))
		}
	})
}

// AT MOST EIGHT READS ASK NODES AT ONCE: with all eight taken, a ninth waits five seconds for
// one and is said busy, a job its caller may not see is refused at once without waiting, and
// a place given back is taken again.
func TestAtMostEightLogReadsAskNodesAtOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		repos := map[string]string{lease(99): "acme/secret"}
		for i := range 10 {
			repos[lease(i)] = "acme/api"
		}
		logs := &fakeLogs{repo: repos, gate: make(chan struct{}), lines: api.JobLogLines{Held: true}}
		a := logsAPI(t, logs)

		// A PERSON EACH, so no one person's share is what bounds them.
		serve := func(i int, l string) *httptest.ResponseRecorder {
			g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
				Subject: fmt.Sprint("p", i), SubjectID: fmt.Sprint(100 + i)}, testScope(nil, []string{"acme/api"}),
				now.Add(time.Hour))
			t.Cleanup(g.End)
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(webauth.WithGrant(t.Context(), g),
				http.MethodGet, "/api/v1/jobs/"+l+"/logs/lines?first=0&last=0", http.NoBody)
			a.ServeHTTP(rec, req)

			return rec
		}

		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() { serve(i, lease(i)) })
		}
		synctest.Wait()
		if n := logs.reads(); n != 8 {
			t.Fatalf("%d reads asked nodes at once; want 8", n)
		}

		start := time.Now()
		if blind := serve(20, lease(99)); blind.Code != http.StatusNotFound || time.Since(start) != 0 {
			t.Errorf("a job its caller may not see, with every place taken: %d after %v; want 404 at once",
				blind.Code, time.Since(start))
		}

		start = time.Now()
		if ninth := serve(8, lease(8)); ninth.Code != http.StatusServiceUnavailable || time.Since(start) != 5*time.Second {
			t.Errorf("a ninth read with every place taken: %d after %v; want 503 after five seconds", ninth.Code,
				time.Since(start))
		}

		close(logs.gate)
		wg.Wait()
		if again := serve(9, lease(9)); again.Code != http.StatusOK || logs.reads() != 9 {
			t.Errorf("a read once places were given back: %d, %d reads; want 200 and nine", again.Code, logs.reads())
		}

		// THE NINTH, WHOSE WAIT TIMED OUT, HOLDS NOTHING: two reads of theirs at once each take a
		// place.
		logs.mu.Lock()
		logs.gate = make(chan struct{})
		logs.mu.Unlock()
		for range 2 {
			wg.Go(func() { serve(8, lease(8)) })
		}
		synctest.Wait()
		if n := logs.reads(); n != 11 {
			t.Errorf("%d reads; want the ninth's two more, none of their share kept by the wait that timed out", n)
		}
		close(logs.gate)
		wg.Wait()
	})
}

// A JOB'S STEPS ARE READ ONLY ONCE THE JOB IS ADMITTED: with every place that reads the index
// taken, a job its caller may not see is refused at once.
func TestAJobsStepsAreAdmittedBeforeTheyWait(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		repos := map[string]string{lease(99): "acme/secret"}
		for i := range 5 {
			repos[lease(i)] = "acme/api"
		}
		logs := &fakeLogs{repo: repos, chunkGate: make(chan struct{})}
		a := logsAPI(t, logs)

		serve := func(i int, l string) *httptest.ResponseRecorder {
			g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
				Subject: fmt.Sprint("p", i), SubjectID: fmt.Sprint(100 + i)}, testScope(nil, []string{"acme/api"}),
				now.Add(time.Hour))
			t.Cleanup(g.End)
			rec := httptest.NewRecorder()
			a.ServeHTTP(rec, httptest.NewRequestWithContext(webauth.WithGrant(t.Context(), g), http.MethodGet,
				"/api/v1/jobs/"+l+"/logs", http.NoBody))

			return rec
		}

		var wg sync.WaitGroup
		for i := range 4 {
			wg.Go(func() { serve(i, lease(i)) })
		}
		synctest.Wait()

		start := time.Now()
		if blind := serve(20, lease(99)); blind.Code != http.StatusNotFound || time.Since(start) != 0 {
			t.Errorf("a job its caller may not see, with every index place taken: %d after %v; want 404 at once",
				blind.Code, time.Since(start))
		}

		start = time.Now()
		if fifth := serve(4, lease(4)); fifth.Code != http.StatusServiceUnavailable || time.Since(start) != 5*time.Second {
			t.Errorf("a fifth read of the index with four under way: %d after %v; want 503 after five seconds",
				fifth.Code, time.Since(start))
		}
		close(logs.chunkGate)
		wg.Wait()
	})
}

// A CHUNK OVERLAPPING ONE BEFORE IT COUNTS ONLY ITS NEW LINES, and one wholly within another
// counts none.
func TestOverlappingChunksAreCountedOnce(t *testing.T) {
	t.Parallel()

	logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}, chunks: []api.LogChunk{
		{FirstLine: 0, Lines: 4, Step: 0}, {FirstLine: 1, Lines: 2, Step: 0}, {FirstLine: 2, Lines: 4, Step: 1}}}
	code, body := get(t, logsAPI(t, logs), grantFor(t, "acme/api"), "/api/v1/jobs/{lease}/logs",
		"/api/v1/jobs/"+lease(1)+"/logs")
	var got api.JobLog
	if err := json.Unmarshal(body, &got); err != nil || code != http.StatusOK {
		t.Fatalf("%d %v %s", code, err, body)
	}

	want := []api.JobLogStep{{Step: 0, FirstLine: 0, LastLine: 3, Lines: 4, Ranges: []api.LogRange{{First: 0, Last: 3}}},
		{Step: 1, FirstLine: 4, LastLine: 5, Lines: 2, Ranges: []api.LogRange{{First: 4, Last: 5}}}}
	if fmt.Sprintf("%+v", got.Steps) != fmt.Sprintf("%+v", want) || got.Incomplete {
		t.Errorf("steps = %+v (incomplete %v)\nwant    %+v", got.Steps, got.Incomplete, want)
	}
}

// A JOB'S LOG IS ADMITTED AGAIN BY ITS ROW ONCE READ (#519): a job proved, while its log was read, to a
// repository the caller does not see answers as one that does not exist, and none of its log is written.
func TestAJobsLogIsAdmittedAgainByItsRowOnceRead(t *testing.T) {
	t.Parallel()

	logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"},
		chunks: []api.LogChunk{{FirstLine: 0, Lines: 3, StepName: "secret-step"}},
		lines:  api.JobLogLines{Lines: []api.JobLogLine{{Line: 0, Text: "secret-text"}}}}
	jobs := &fakeJobs{admissionNow: map[string]alloc.JobRepository{lease(1): provedJob("acme/other")}}
	a := logsAPIOf(t, logs, jobs)
	g := grantFor(t, "acme/api")

	for pattern, target := range map[string]string{
		"/api/v1/jobs/{lease}/logs":       "/api/v1/jobs/" + lease(1) + "/logs",
		"/api/v1/jobs/{lease}/logs/lines": "/api/v1/jobs/" + lease(1) + "/logs/lines?first=0&last=9",
	} {
		code, body := get(t, a, g, pattern, target)
		if code != http.StatusNotFound || strings.Contains(string(body), "secret") {
			t.Errorf("%s of a job proved elsewhere once read: %d %s; want 404 and none of its log", target, code, body)
		}
	}
	if logs.reads() == 0 {
		t.Error("the log was never read, so the second admission was never what refused")
	}
}

// A JOB'S LOG IT COULD NOT TELL OF IS COULD-NOT-TELL (#519): a proved job of a name the grant holds
// without GitHub's ids answers 503 on its steps and its lines, never as a job that does not exist.
func TestAJobsLogItCouldNotTellOfIsCouldNotTell(t *testing.T) {
	t.Parallel()

	logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}, chunks: []api.LogChunk{{FirstLine: 0, Lines: 3}}}
	a := logsAPI(t, logs)
	g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "octocat", SessionID: lease(994)}, webauth.NewScope(nil, []string{"acme/api"}), now.Add(time.Hour))
	t.Cleanup(g.End)

	for pattern, target := range map[string]string{
		"/api/v1/jobs/{lease}/logs":       "/api/v1/jobs/" + lease(1) + "/logs",
		"/api/v1/jobs/{lease}/logs/lines": "/api/v1/jobs/" + lease(1) + "/logs/lines?first=0&last=9",
	} {
		if code, body := get(t, a, g, pattern, target); code != http.StatusServiceUnavailable {
			t.Errorf("%s of a name held without ids: %d %s; want 503", target, code, body)
		}
	}
}
