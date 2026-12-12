package app

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/usage"
)

// fakeUsagePlane is the nodes as the edge's usage reader asks them, saying what it was asked.
type fakeUsagePlane struct {
	res   nodeapi.UsageReadResult
	err   error
	asked []string
}

func (p *fakeUsagePlane) ReadJobUsage(_ context.Context, node string, spec nodeapi.UsageReadSpec,
) (nodeapi.UsageReadResult, error) {
	p.asked = append(p.asked, node+"/"+spec.Lease)

	return p.res, p.err
}

// runningJob is a job of repository acme/api that GitHub started on n1.
func runningJob(t *testing.T) (*alloc.Allocator, string) {
	t.Helper()

	a, leaseID := jobOn(t)
	if err := a.RecordJobIdentity(t.Context(), leaseID, alloc.HistoryJob{JobID: "41", Owner: "acme",
		Repository: "api"}); err != nil {
		t.Fatal(err)
	}
	for _, to := range []alloc.Phase{alloc.PhaseLaunching, alloc.PhaseOnline, alloc.PhaseBusy} {
		l, err := a.Lease(t.Context(), leaseID)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Advance(t.Context(), leaseID, l.Epoch, to); err != nil {
			t.Fatalf("advance to %s: %v", to, err)
		}
	}

	return a, leaseID
}

func encodedLive(t *testing.T) []byte {
	t.Helper()

	data, _, err := usage.EncodeSeriesGaps([]usage.Point{{OffsetMillis: 0}, {OffsetMillis: 1000, CPUUsage: 250_000},
		{OffsetMillis: 2000, CPUUsage: 900_000}}, time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC), 1<<16)
	if err != nil {
		t.Fatal(err)
	}

	return data
}

// A RUNNING JOB WITH NO USAGE REPORT YET IS READ FROM THE NODE RUNNING IT (#1765), once its
// repository is admitted, and its series is said to be live.
func TestARunningJobsSeriesIsWhatItsNodeMeasuredSoFar(t *testing.T) {
	t.Parallel()

	a, leaseID := runningJob(t)
	plane := &fakeUsagePlane{res: nodeapi.UsageReadResult{Measuring: true, IntervalMillis: 1000, Samples: 50,
		Unmeasured: []string{alloc.UsageEnergy}, Series: encodedLive(t)}}
	jobs := &edgeJobs{a: a, usage: plane}

	s, err := jobs.Series(t.Context(), leaseID, func(j alloc.JobRepository) bool { return j.Name == "acme/api" })
	if err != nil {
		t.Fatalf("Series: %v", err)
	}
	if !slices.Equal(plane.asked, []string{"n1/" + leaseID}) {
		t.Errorf("the plane was asked %v, want the job's node for its lease", plane.asked)
	}
	if !s.Live || s.Unavailable != "" || len(s.Points) != 3 || s.Points[2].CPUMicros != 900_000 {
		t.Errorf("series = %+v, want the node's three points, live", s)
	}
	// THE SAMPLER'S COUNT, past the points the node thinned its series to.
	if s.Samples != 50 {
		t.Errorf("%d samples, want the node's 50", s.Samples)
	}
	if s.IntervalMillis != 1000 || !slices.Equal(s.Unmeasured, []string{alloc.UsageEnergy}) {
		t.Errorf("interval %d, unmeasured %v; want the node's", s.IntervalMillis, s.Unmeasured)
	}

	// ANOTHER'S JOB IS NO JOB, and its node is never asked.
	plane.asked = nil
	if _, err := jobs.Series(t.Context(), leaseID, func(alloc.JobRepository) bool { return false }); !errors.Is(err,
		jobrecord.ErrNotAdmitted) || len(plane.asked) != 0 {
		t.Errorf("a job not admitted: %v, the plane asked %v", err, plane.asked)
	}
}

// WHAT THE NODE COULD NOT SAY IS SAID AS SUCH, never as a job that used nothing, and a job
// that is not running is not asked about.
func TestARunningJobsUsageTheNodeCannotTellIsSaidSo(t *testing.T) {
	t.Parallel()

	everyone := func(alloc.JobRepository) bool { return true }
	for name, tc := range map[string]struct {
		plane *fakeUsagePlane
		want  string
	}{
		"too old":       {&fakeUsagePlane{err: nodeplane.ErrNodeTooOld}, liveUsageNodeOld},
		"away":          {&fakeUsagePlane{err: nodeplane.ErrNoNode}, liveUsageNodeAway},
		"failed":        {&fakeUsagePlane{err: errors.New("busy")}, liveUsageNodeAway},
		"not measuring": {&fakeUsagePlane{res: nodeapi.UsageReadResult{}}, liveUsageNotMeasure},
		"undecodable": {&fakeUsagePlane{res: nodeapi.UsageReadResult{Measuring: true, IntervalMillis: 1000,
			Samples: 9, Series: []byte("no")}}, "the running job's series could not be read back from its node"},
		"measuring, nothing sent": {&fakeUsagePlane{res: nodeapi.UsageReadResult{Measuring: true,
			IntervalMillis: 1000}}, liveUsageMalformed},
		"no interval": {&fakeUsagePlane{res: nodeapi.UsageReadResult{Measuring: true, Series: []byte{1}}}, liveUsageMalformed},
		"a series past its bound": {&fakeUsagePlane{res: nodeapi.UsageReadResult{Measuring: true, IntervalMillis: 1000,
			Series: make([]byte, nodeapi.MaxUsageReadBytes+1)}}, liveUsageMalformed},
		"a series, not measuring": {&fakeUsagePlane{res: nodeapi.UsageReadResult{IntervalMillis: 1000,
			Series: []byte{1}}}, liveUsageMalformed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a, leaseID := runningJob(t)
			s, err := (&edgeJobs{a: a, usage: tc.plane}).Series(t.Context(), leaseID, everyone)
			if err != nil {
				t.Fatalf("Series: %v", err)
			}
			if s.Live || len(s.Points) != 0 || s.Samples != 0 || s.Unavailable != tc.want {
				t.Errorf("series = %+v, want none, said %q", s, tc.want)
			}
		})
	}

	t.Run("not started", func(t *testing.T) {
		t.Parallel()

		a, leaseID := jobOn(t)
		if err := a.RecordJobIdentity(t.Context(), leaseID, alloc.HistoryJob{JobID: "41", Owner: "acme",
			Repository: "api"}); err != nil {
			t.Fatal(err)
		}
		plane := &fakeUsagePlane{}
		s, err := (&edgeJobs{a: a, usage: plane}).Series(t.Context(), leaseID, everyone)
		if err != nil {
			t.Fatalf("Series: %v", err)
		}
		if len(plane.asked) != 0 || s.Unavailable != jobrecord.NoUsageReport {
			t.Errorf("a job not started: the plane asked %v, series said %q", plane.asked, s.Unavailable)
		}
	})
}

// A JOB'S ROW THAT CANNOT BE READ IS COULD-NOT-TELL, never a job with no report yet, and no
// node is asked.
func TestARunningJobWhoseRowCannotBeReadIsAnError(t *testing.T) {
	t.Parallel()

	a, leaseID := runningJob(t)
	plane := &fakeUsagePlane{res: nodeapi.UsageReadResult{Measuring: true, IntervalMillis: 1000,
		Series: encodedLive(t)}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := liveSeries(ctx, a, plane, leaseID, jobrecord.Series{Unavailable: jobrecord.NoUsageReport})
	if !errors.Is(err, context.Canceled) || len(plane.asked) != 0 {
		t.Errorf("a row that could not be read: %v, the plane asked %v; want the error and no node asked",
			err, plane.asked)
	}
}
