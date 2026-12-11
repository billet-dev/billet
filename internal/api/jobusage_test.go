package api_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/jobrecord"
	"github.com/junioryono/billet/internal/usage"
	"github.com/junioryono/billet/internal/webauth"
)

func usagePath(n int) string { return "/api/v1/jobs/" + lease(n) + "/usage" }

const usagePattern = "/api/v1/jobs/{lease}/usage"

// usageAt is the series the grant is answered for target.
func usageAt(t *testing.T, a *api.API, g *webauth.Grant, target string) api.JobUsageSeries {
	t.Helper()
	code, body := get(t, a, g, usagePattern, target)

	return seriesOf(t, code, body)
}

func seriesOf(t *testing.T, code int, body []byte) api.JobUsageSeries {
	t.Helper()

	var s api.JobUsageSeries
	if err := json.Unmarshal(body, &s); err != nil || code != http.StatusOK {
		t.Fatalf("%d %v %s", code, err, body)
	}

	return s
}

// aSeries is n samples a second apart, each column climbing, memory a level, and
// the third interval one the sampler missed.
func aSeries(n int) jobrecord.Series {
	points := make([]usage.Point, n)
	for i := range points {
		points[i] = usage.Point{OffsetMillis: int64(i) * 1000, CPUUsage: int64(i) * 500_000,
			MemoryCurrent: int64(100+i%7) << 20, DiskRead: int64(i) << 10, DiskWrite: int64(i) << 12,
			NetRx: int64(i) * 300, NetTx: int64(i) * 200}
	}
	if n > 3 {
		points[3].Gap = usage.GapMissedTick
	}

	return jobrecord.SeriesOf(&usage.Timeline{First: now.Add(-time.Hour), Points: points}, "",
		&alloc.RecordedUsage{JobUsage: alloc.JobUsage{Unmeasured: []string{"energy"}, IntervalMillis: 1000}})
}

// A JOB'S USAGE IS ITS HOST'S SERIES, every column as the report carried it, its
// start on the host's clock, a missed interval named, and the groups the host
// did not measure said.
func TestAJobsUsageIsItsHostsSeries(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{series: map[string]jobrecord.Series{lease(1): aSeries(10)},
		seriesRepo: map[string]string{lease(1): "acme/api"}}
	s := usageAt(t, newAPI(t, jobs), grantFor(t, "acme/api"), usagePath(1))

	if s.Unavailable != "" || s.Samples != 10 || len(s.Points) != 10 || s.IntervalMillis != 1000 ||
		s.StartedAt != now.Add(-time.Hour).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("series = %+v", s)
	}
	last := s.Points[9]
	if last.OffsetMillis != 9000 || last.CPUMicros != 4_500_000 || last.MemoryBytes != 102<<20 ||
		last.DiskReadBytes != 9<<10 || last.DiskWriteBytes != 9<<12 || last.NetRxBytes != 2700 || last.NetTxBytes != 1800 {
		t.Errorf("last point = %+v", last)
	}
	if s.Points[3].Gap != usage.GapMissedTick.String() || s.Points[2].Gap != "" {
		t.Errorf("gaps %q and %q; want the missed tick named on its point alone", s.Points[2].Gap, s.Points[3].Gap)
	}
	if len(s.Unmeasured) != 1 || s.Unmeasured[0] != "energy" {
		t.Errorf("unmeasured = %v", s.Unmeasured)
	}
	if s.Live {
		t.Error("a recorded series is said to be live")
	}
}

// A RUNNING JOB'S SERIES SO FAR IS SAID TO BE LIVE (#1765), so a reader knows it is not the
// job's final record.
func TestARunningJobsSeriesIsSaidToBeLive(t *testing.T) {
	t.Parallel()

	live := aSeries(4)
	live.Live = true
	jobs := &fakeJobs{series: map[string]jobrecord.Series{lease(1): live},
		seriesRepo: map[string]string{lease(1): "acme/api"}}
	s := usageAt(t, newAPI(t, jobs), grantFor(t, "acme/api"), usagePath(1))

	if !s.Live || len(s.Points) != 4 {
		t.Errorf("series = %+v, want its four points, live", s)
	}
}

// A LONG SERIES IS THINNED TO A BOUND, every total kept and a gap among the points
// dropped carried by the one kept after it.
func TestALongSeriesIsThinnedWithEveryTotalKept(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{series: map[string]jobrecord.Series{lease(1): aSeries(5000)},
		seriesRepo: map[string]string{lease(1): "acme/api"}}
	s := usageAt(t, newAPI(t, jobs), grantFor(t, "acme/api"), usagePath(1))

	if s.Samples != 5000 || len(s.Points) == 0 || len(s.Points) > 720 {
		t.Fatalf("%d samples thinned to %d points; want at most 720", s.Samples, len(s.Points))
	}
	if last := s.Points[len(s.Points)-1]; last.OffsetMillis != 4_999_000 || last.CPUMicros != 4999*500_000 ||
		last.DiskWriteBytes != 4999<<12 {
		t.Errorf("last point = %+v; want the series' own last, every total kept", last)
	}
	gaps := 0
	for _, p := range s.Points {
		if p.Gap != "" {
			gaps++
		}
	}
	if gaps != 1 {
		t.Errorf("%d points carry a gap; want the one kept after the missed interval", gaps)
	}
}

// A JOB THE CALLER MAY NOT SEE IS ONE THAT DOES NOT EXIST, its series never read;
// a series that cannot be read is could-not-tell, quoting nothing of why.
func TestAJobsUsageIsItsRepositorysAlone(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{series: map[string]jobrecord.Series{lease(1): aSeries(10)},
		seriesRepo: map[string]string{lease(1): "acme/secret"}}
	a := newAPI(t, jobs)
	for _, target := range []string{usagePath(1), usagePath(2), "/api/v1/jobs/not-a-lease/usage"} {
		code, body := get(t, a, grantFor(t, "acme/api"), usagePattern, target)
		if code != http.StatusNotFound || codeOf(t, body) != api.CodeNotFound ||
			!strings.Contains(string(body), "no job you may see has that lease") {
			t.Errorf("%s: %d %s; want the same 404 as a job that does not exist", target, code, body)
		}
	}
	if jobs.seriesRead != 0 {
		t.Errorf("%d series read past their admission", jobs.seriesRead)
	}

	broken := &fakeJobs{seriesErr: errors.New("disk on fire")}
	code, body := get(t, newAPI(t, broken), grantFor(t, "acme/api"), usagePattern, usagePath(1))
	if code != http.StatusServiceUnavailable || codeOf(t, body) != api.CodeUnavailable || strings.Contains(string(body), "disk") {
		t.Errorf("%d %s; want 503 could-not-tell, quoting nothing", code, body)
	}
}

// A JOB WITH NO SERIES SAYS WHY, never as a series of nothing.
func TestAJobWithNoSeriesSaysWhy(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{series: map[string]jobrecord.Series{
		lease(1): jobrecord.SeriesOf(nil, "no usage report was recorded", nil),
		lease(2): jobrecord.SeriesOf(&usage.Timeline{First: now}, "", nil),
	}, seriesRepo: map[string]string{lease(1): "acme/api", lease(2): "acme/api"}}
	a := newAPI(t, jobs)

	for n, want := range map[int]string{1: "no usage report was recorded", 2: "the usage report came with no samples"} {
		s := usageAt(t, a, grantFor(t, "acme/api"), usagePath(n))
		if s.Unavailable != want || len(s.Points) != 0 || s.StartedAt != "" || s.Samples != 0 {
			t.Errorf("job %d: %+v; want why there is none, %q", n, s, want)
		}
	}
}

// A REQUEST THE ROUTE DOES NOT UNDERSTAND IS REFUSED, and one person reads at most
// sixty series a minute.
func TestAJobsUsageRefusesWhatItCannotAnswer(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{series: map[string]jobrecord.Series{lease(1): aSeries(3)},
		seriesRepo: map[string]string{lease(1): "acme/api"}}
	a := newAPI(t, jobs)
	if code, body := get(t, a, grantFor(t, "acme/api"), usagePattern, usagePath(1)+"?points=5000"); code != http.StatusBadRequest ||
		codeOf(t, body) != api.CodeBadRequest {
		t.Errorf("a parameter: %d %s; want 400", code, body)
	}
	// THE REFUSED REQUEST WAS REFUSED BEFORE IT COUNTED: sixty more are answered.
	for i := range 60 {
		if code, body := get(t, a, grantFor(t, "acme/api"), usagePattern, usagePath(1)); code != http.StatusOK {
			t.Fatalf("request %d: %d %s", i+1, code, body)
		}
	}
	code, body := get(t, a, grantFor(t, "acme/api"), usagePattern, usagePath(1))
	if code != http.StatusTooManyRequests || codeOf(t, body) != api.CodeTooManyRequests {
		t.Errorf("the sixty-first: %d %s; want 429", code, body)
	}

	// THE LIMIT IS A PERSON'S OWN: another person is still answered.
	other := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "hubot", SubjectID: "4242", SessionID: lease(998)}, webauth.NewScope(nil, []string{"acme/api"}),
		now.Add(time.Hour))
	t.Cleanup(other.End)
	if code, body := get(t, a, other, usagePattern, usagePath(1)); code != http.StatusOK {
		t.Errorf("another person past the first's limit: %d %s; want 200", code, body)
	}
}
