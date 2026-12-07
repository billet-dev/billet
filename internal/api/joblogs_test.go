package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/jobrecord"
	"github.com/junioryono/billet/internal/webauth"
)

// fakeLogs is a job's log as the API reads it: chunks and lines for jobs of a repository,
// admitted as the edge's reader admits them, before anything of the log is read.
type fakeLogs struct {
	mu     sync.Mutex
	repo   map[string]string
	chunks []api.LogChunk
	cut    bool
	lines  api.JobLogLines
	err    error
	gate   chan struct{}
	// read counts the reads past admission; asked the ranges Lines was asked.
	read  int
	asked [][2]int64
}

func (f *fakeLogs) admit(lease string, admit func(string) bool) error {
	repo, ok := f.repo[lease]
	switch {
	case !ok:
		return alloc.ErrLeaseNotFound
	case !admit(repo):
		return jobrecord.ErrNotAdmitted
	}

	return nil
}

func (f *fakeLogs) Chunks(_ context.Context, lease string, admit func(string) bool) ([]api.LogChunk, bool, error) {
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

func (f *fakeLogs) Lines(ctx context.Context, lease string, admit func(string) bool, first, last int64,
) (api.JobLogLines, error) {
	f.mu.Lock()
	if err := f.admit(lease, admit); err != nil {
		f.mu.Unlock()

		return api.JobLogLines{}, err
	}
	f.read++
	f.asked = append(f.asked, [2]int64{first, last})
	gate, lines, err := f.gate, f.lines, f.err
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

	opts := []api.Option{}
	if logs != nil {
		opts = append(opts, api.WithJobLogs(logs))
	}
	a, err := api.New(&fakeJobs{}, nil, nil, nil, func() time.Time { return now }, opts...)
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

	want := []api.JobLogStep{{Step: 0, FirstLine: 0, LastLine: 3, Lines: 4},
		{Step: 1, Name: "Run tests", FirstLine: 4, LastLine: 21, Lines: 16},
		{Step: 2, Name: "Upload", FirstLine: 19, LastLine: 20, Lines: 2}}
	if len(got.Steps) != len(want) {
		t.Fatalf("steps = %+v; want %+v", got.Steps, want)
	}
	for i := range want {
		if got.Steps[i] != want[i] {
			t.Errorf("step %d = %+v; want %+v", i, got.Steps[i], want[i])
		}
	}
	if !got.Cut || got.Notice != api.LogNotice {
		t.Errorf("cut %v, notice %q; want the cut said, under the log's notice", got.Cut, got.Notice)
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

	code, body := get(t, logsAPI(t, nil), grantFor(t, "acme/api"), "/api/v1/jobs/{lease}/logs",
		"/api/v1/jobs/"+lease(1)+"/logs")
	if code != http.StatusNotImplemented || codeOf(t, body) != api.CodeNotOffered {
		t.Errorf("no reader: %d %s; want 501", code, body)
	}

	logs := &fakeLogs{repo: map[string]string{lease(1): "acme/api"}}
	a := logsAPI(t, logs)
	g := grantFor(t, "acme/api")
	for i := range 120 {
		if code, body := get(t, a, g, "/api/v1/jobs/{lease}/logs", "/api/v1/jobs/"+lease(1)+"/logs"); code != http.StatusOK {
			t.Fatalf("read %d: %d %s", i+1, code, body)
		}
	}
	code, body = get(t, a, g, "/api/v1/jobs/{lease}/logs", "/api/v1/jobs/"+lease(1)+"/logs")
	if code != http.StatusTooManyRequests || codeOf(t, body) != api.CodeTooManyRequests {
		t.Errorf("the 121st read in a minute: %d %s; want 429", code, body)
	}
}

// AT MOST EIGHT READS ASK NODES AT ONCE: a ninth waits for one to end.
func TestAtMostEightLogReadsAskNodesAtOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		repos := map[string]string{}
		for i := range 9 {
			repos[lease(i)] = "acme/api"
		}
		logs := &fakeLogs{repo: repos, gate: make(chan struct{}), lines: api.JobLogLines{Held: true}}
		a := logsAPI(t, logs)

		var wg sync.WaitGroup
		for i := range 9 {
			req := httptest.NewRequestWithContext(webauth.WithGrant(t.Context(), grantFor(t, "acme/api")),
				http.MethodGet, "/api/v1/jobs/"+lease(i)+"/logs/lines?first=0&last=0", http.NoBody)
			wg.Go(func() { a.ServeHTTP(httptest.NewRecorder(), req) })
		}

		synctest.Wait()
		if n := logs.reads(); n != 8 {
			t.Errorf("%d reads asked nodes at once; want 8", n)
		}

		close(logs.gate)
		wg.Wait()
		if n := logs.reads(); n != 9 {
			t.Errorf("%d reads in all; want the ninth once a place was free", n)
		}
	})
}
