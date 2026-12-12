package fleetops

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/state"
)

// retireEveryJob finishes lease and deletes the detail of every job in the
// ledger at stateDir, as the control plane does past its retention.
func retireEveryJob(t *testing.T, stateDir, lease string) {
	t.Helper()

	seedLedger(t, stateDir)

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Fatalf("close the ledger: %v", err)
		}
	}()
	tier := config.Tier{Label: "billet-2vcpu", Provider: config.ProviderDocker, GuestOS: config.GuestLinux,
		VCPU: 2, Memory: 8 * config.GiB, Image: "ubuntu:24.04"}
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}
	retireWith(t, a, lease)
}

// retireWith finishes lease and deletes the detail and the series of every job a can reach, each past
// its own retention (#519).
func retireWith(t *testing.T, a *alloc.Allocator, lease string) {
	t.Helper()

	held, err := a.Lease(t.Context(), lease)
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	if err := a.Release(t.Context(), held.ID, held.Epoch, alloc.PhaseDone); err != nil {
		t.Fatalf("Release: %v", err)
	}
	ids, err := a.JobsWithRetirableDetail(t.Context(), time.Now().Add(time.Hour), 100)
	if err != nil {
		t.Fatalf("JobsWithRetirableDetail: %v", err)
	}
	got, err := a.RetireJobDetail(t.Context(), ids)
	if err != nil {
		t.Fatalf("RetireJobDetail: %v", err)
	}
	ids, err = a.JobsWithRetirableSeries(t.Context(), time.Now().Add(time.Hour), 100)
	if err != nil {
		t.Fatalf("JobsWithRetirableSeries: %v", err)
	}
	series, err := a.RetireJobSeries(t.Context(), ids)
	if err != nil || max(got.Jobs, series.Jobs) != 1 {
		t.Fatalf("retired detail %+v and series %+v (%v), want the one job", got, series, err)
	}
}

// A RETIRED JOB SAYS ITS DETAIL WAS RETIRED, in the text report, the JSON
// record and the page, rather than that its series, destinations or guest
// report were never measured; its usage summary is still shown.
func TestARetiredJobSaysItsDetailWasRetired(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	fakeJobsGitHub(t, noJobs)
	usage := &alloc.JobUsage{
		Source: alloc.UsageSourceHost, Unmeasured: []string{alloc.UsageEnergy},
		Samples: 60, IntervalMillis: 1000, WindowMillis: 60_000,
		CPUUserMicros: 1_000_000, MemoryPeakBytes: 1 << 30, NetRxBytes: 1 << 20,
		Destinations: &alloc.JobDestinations{Destinations: []alloc.JobDestination{
			{Addr: "140.82.112.3", SentBytes: 1, ReceivedBytes: 2, Connections: 1}}},
	}
	lease := seedJob(t, stateDir, jobSeed{requestID: 77, job: &forgedJob, usage: usage,
		series: &alloc.UsageSeries{Codec: alloc.UsageSeriesCodec, Data: []byte{0, 1, 2}}})
	retireEveryJob(t, stateDir, lease)

	text := capture(t, func() {
		if err := Jobs(t.Context(), processEnv(), []string{"show", "--config", cfg, lease}); err != nil {
			t.Errorf("billet jobs show: %v", err)
		}
	})
	for _, want := range []string{"detail     retired ", "past server.job_detail_retention",
		"destinations retired ", "guest      retired ", "usage      measured by the host epyc-1"} {
		if !strings.Contains(text, want) {
			t.Errorf("the report does not say %q:\n%s", want, text)
		}
	}
	for _, never := range []string{"destinations not measured", noGuestReport} {
		if strings.Contains(text, never) {
			t.Errorf("a retired job's report says %q:\n%s", never, text)
		}
	}

	raw := capture(t, func() {
		if err := Jobs(t.Context(), processEnv(), []string{"show", "--config", cfg, "--json", lease}); err != nil {
			t.Errorf("billet jobs show --json: %v", err)
		}
	})
	var record struct {
		DetailRetiredAt string `json:"detail_retired_at"`
		Usage           struct {
			SeriesUnavailable string `json:"series_unavailable"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		t.Fatalf("decode the record: %v\n%s", err, raw)
	}
	if record.DetailRetiredAt == "" || !strings.HasPrefix(record.Usage.SeriesUnavailable, "retired ") {
		t.Errorf("the record says detail_retired_at %q and series_unavailable %q; want both to say retired",
			record.DetailRetiredAt, record.Usage.SeriesUnavailable)
	}

	page := capture(t, func() {
		if err := Jobs(t.Context(), processEnv(), []string{"show", "--config", cfg, "--html", lease}); err != nil {
			t.Errorf("billet jobs show --html: %v", err)
		}
	})
	if !strings.Contains(page, "Destinations retired ") {
		t.Error("the page does not say the job's destinations were retired")
	}
	if strings.Contains(page, "Destinations not measured") {
		t.Error("the page says a retired job's destinations were not measured")
	}
}

// A RETIREMENT THAT COMMITS WHILE A REPORT IS READ IS IN THE REPORT. The first
// build read the job unretired; the detail is retired before the marker is read
// again, and what is printed is the rebuilt report, which says so, rather than
// the first, which would show the detail as kept or missing without a reason.
// Not parallel: it sets the package's afterJobShown.
func TestARetirementDuringAReportIsInTheReport(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	fakeJobsGitHub(t, noJobs)
	usage := &alloc.JobUsage{Source: alloc.UsageSourceHost, Unmeasured: []string{alloc.UsageEnergy},
		Samples: 60, IntervalMillis: 1000, WindowMillis: 60_000}
	lease := seedJob(t, stateDir, jobSeed{requestID: 78, job: &forgedJob, usage: usage,
		series: &alloc.UsageSeries{Codec: alloc.UsageSeriesCodec, Data: []byte{0, 1, 2}}})

	afterJobShown = func(a *alloc.Allocator) {
		afterJobShown = nil
		retireWith(t, a, lease)
	}
	t.Cleanup(func() { afterJobShown = nil })

	text := capture(t, func() {
		if err := Jobs(t.Context(), processEnv(), []string{"show", "--config", cfg, lease}); err != nil {
			t.Errorf("billet jobs show: %v", err)
		}
	})
	// A JOB WITH A SERIES AND NO OTHER DETAIL HAS ITS SERIES RETIRED, past its own retention (#519).
	if !strings.Contains(text, "series     retired ") {
		t.Errorf("a report read across a retirement does not say the series was retired:\n%s", text)
	}
}

// THE JSON RECORD IS REBUILT ACROSS A RETIREMENT TOO, through jobrecord.Read,
// which the control plane's API reads by: the record printed is the rebuilt one,
// with the marker and the series it no longer has, never the first build's.
// Not parallel: it sets the package's afterJobShown.
func TestARetirementDuringARecordIsInTheRecord(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	fakeJobsGitHub(t, noJobs)
	usage := &alloc.JobUsage{Source: alloc.UsageSourceHost, Unmeasured: []string{alloc.UsageEnergy},
		Samples: 60, IntervalMillis: 1000, WindowMillis: 60_000}
	lease := seedJob(t, stateDir, jobSeed{requestID: 79, job: &forgedJob, usage: usage,
		series: &alloc.UsageSeries{Codec: alloc.UsageSeriesCodec, Data: []byte{0, 1, 2}}})

	afterJobShown = func(a *alloc.Allocator) {
		afterJobShown = nil
		retireWith(t, a, lease)
	}
	t.Cleanup(func() { afterJobShown = nil })

	raw := capture(t, func() {
		if err := Jobs(t.Context(), processEnv(), []string{"show", "--config", cfg, "--json", lease}); err != nil {
			t.Errorf("billet jobs show --json: %v", err)
		}
	})
	if afterJobShown != nil {
		t.Fatal("the record was printed without the retirement committed between its builds")
	}
	var record struct {
		SeriesRetiredAt string `json:"series_retired_at"`
		Usage           struct {
			SeriesUnavailable string `json:"series_unavailable"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		t.Fatalf("decode the record: %v\n%s", err, raw)
	}
	if record.SeriesRetiredAt == "" || !strings.HasPrefix(record.Usage.SeriesUnavailable, "retired ") {
		t.Errorf("a record read across a retirement says series_retired_at %q and series_unavailable %q; "+
			"want both to say retired", record.SeriesRetiredAt, record.Usage.SeriesUnavailable)
	}
}

// TWO RETIREMENTS COMMITTED DURING TWO BUILDS ARE BOTH IN WHAT IS ANSWERED (#519): the detail's after
// the first build read the record, the series' after the second, and the answer is the third build's,
// which read both, never the second's, which read only the first.
func TestTwoRetirementsDuringTwoBuildsAreBothAnswered(t *testing.T) {
	t.Parallel()

	a, lease := retirableJob(t)

	var builds int
	var answered string

	err := jobrecord.Consistently(t.Context(), a, lease, func() (string, error) {
		builds++

		rec, err := a.Job(t.Context(), lease)
		if err != nil {
			return jobrecord.UnreadMarker, err
		}
		answered = jobrecord.RetiredMarker(rec)

		// EACH RETIREMENT COMMITS ONCE ITS BUILD HAS READ THE RECORD.
		switch builds {
		case 1:
			err = retireDetail(t, a)
		case 2:
			err = retireSeries(t, a)
		}

		return answered, err
	}, nil)
	if err != nil {
		t.Fatalf("Consistently: %v", err)
	}

	if builds != 3 || strings.HasPrefix(answered, "/") || strings.HasSuffix(answered, "/") || answered == "" {
		t.Errorf("after %d builds the answer read %q; want three builds, the last reading both retirements", builds,
			answered)
	}
}

// A FAILED BUILD IS BUILT AGAIN ONLY WHERE A STAMP MOVED SINCE THE ROW IT READ (#519): a job retired before
// the build read it fails once and answers its own error, and one retired after it read the row is built
// again.
func TestAFailedBuildIsBuiltAgainOnlyWhereAStampMoved(t *testing.T) {
	t.Parallel()

	sentinel := errors.New("a read after the row failed")

	a, lease := retirableJob(t)
	if err := retireDetail(t, a); err != nil {
		t.Fatal(err)
	}
	builds := 0
	err := jobrecord.Consistently(t.Context(), a, lease, func() (string, error) {
		builds++
		rec, err := a.Job(t.Context(), lease)
		if err != nil {
			return jobrecord.UnreadMarker, err
		}

		return jobrecord.RetiredMarker(rec), sentinel
	}, nil)
	if !errors.Is(err, sentinel) || builds != 1 {
		t.Errorf("a job retired before its build failed answered %v after %d builds; want the build's own "+
			"error after one", err, builds)
	}

	b, other := retirableJob(t)
	builds = 0
	err = jobrecord.Consistently(t.Context(), b, other, func() (string, error) {
		builds++
		rec, err := b.Job(t.Context(), other)
		if err != nil {
			return jobrecord.UnreadMarker, err
		}
		if builds > 1 {
			return jobrecord.RetiredMarker(rec), nil
		}
		if err := retireDetail(t, b); err != nil {
			return jobrecord.RetiredMarker(rec), err
		}

		return jobrecord.RetiredMarker(rec), sentinel
	}, nil)
	if err != nil || builds != 2 {
		t.Errorf("a job retired after its build read it answered %v after %d builds; want nil after two", err,
			builds)
	}

	// A ROW THE BUILD COULD NOT READ is a failure no retirement explains.
	builds = 0
	err = jobrecord.Consistently(t.Context(), b, other, func() (string, error) {
		builds++

		return jobrecord.UnreadMarker, sentinel
	}, nil)
	if !errors.Is(err, sentinel) || builds != 1 {
		t.Errorf("a build that could not read the job's row answered %v after %d builds; want its own error "+
			"after one", err, builds)
	}
}

func retireDetail(t *testing.T, a *alloc.Allocator) error {
	t.Helper()

	ids, err := a.JobsWithRetirableDetail(t.Context(), time.Now().Add(time.Hour), 10)
	if err == nil {
		_, err = a.RetireJobDetail(t.Context(), ids)
	}

	return err
}

func retireSeries(t *testing.T, a *alloc.Allocator) error {
	t.Helper()

	ids, err := a.JobsWithRetirableSeries(t.Context(), time.Now().Add(time.Hour), 10)
	if err == nil {
		_, err = a.RetireJobSeries(t.Context(), ids)
	}

	return err
}

// retirableJob is an allocator over a ledger holding one ended job with a usage report, a series and
// destinations, each retirable an hour from now, and its lease.
func retirableJob(t *testing.T) (*alloc.Allocator, string) {
	t.Helper()

	stateDir := t.TempDir()
	usage := &alloc.JobUsage{Source: alloc.UsageSourceHost, Unmeasured: []string{alloc.UsageEnergy},
		Samples: 60, IntervalMillis: 1000, WindowMillis: 60_000,
		Destinations: &alloc.JobDestinations{Destinations: []alloc.JobDestination{
			{Addr: "140.82.112.3", SentBytes: 1, ReceivedBytes: 2, Connections: 1}}}}
	lease := seedJob(t, stateDir, jobSeed{requestID: 80, job: &forgedJob, usage: usage,
		series: &alloc.UsageSeries{Codec: alloc.UsageSeriesCodec, Data: []byte{0, 1, 2}}})
	seedLedger(t, stateDir)

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close the ledger: %v", err)
		}
	})
	tier := config.Tier{Label: "billet-2vcpu", Provider: config.ProviderDocker, GuestOS: config.GuestLinux,
		VCPU: 2, Memory: 8 * config.GiB, Image: "ubuntu:24.04"}
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}
	held, err := a.Lease(t.Context(), lease)
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	if err := a.Release(t.Context(), held.ID, held.Epoch, alloc.PhaseDone); err != nil {
		t.Fatalf("Release: %v", err)
	}

	return a, lease
}
