package rightsize

import (
	"context"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/usage"
)

// A RUN SAYS SOMETHING OF ITS SHAPE ONLY WHEN IT RAN TO A RESULT OF ITS OWN: a failed run does,
// since being killed for memory is how a job fails; a canceled run was stopped by somebody, a run
// with no result never finished, and one billet disrupted was ended by billet.
func TestOnlyARunThatRanToItsOwnResultCounts(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC)
	run := func(result, disruption string) *alloc.JobFact {
		return &alloc.JobFact{Result: result, Disruption: disruption, StartedAt: at, ResultAt: at.Add(time.Minute)}
	}
	for name, tc := range map[string]struct {
		f    *alloc.JobFact
		want bool
	}{
		"succeeded": {run("succeeded", ""), true},
		"failed":    {run("failed", ""), true},
		// THE LEDGER'S OWN WORD, never the constant compared against it.
		"canceled":  {run("canceled", ""), false},
		"no result": {run("", ""), false},
		"disrupted": {run("failed", "spot"), false},
	} {
		if got := rightsizeRunCounts(tc.f); got != tc.want {
			t.Errorf("%s: counts %t, want %t", name, got, tc.want)
		}
	}
}

// A RUN IS MEASURED BY THE WHOLE RECORDED INTERVALS INSIDE IT (#519): a run of a few intervals is not
// measured, and what an edge interval held, shared with the time around the run, is never spread into it.
func TestARunIsMeasuredByTheWholeIntervalsInsideIt(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	// A POINT EVERY FIVE SECONDS FOR TWO MINUTES, one core busy in the first interval alone.
	var points []usage.Point
	for i := range 25 {
		cpu := int64(5_000_000)
		points = append(points, usage.Point{OffsetMillis: int64(i) * 5000, CPUUsage: cpu * min(int64(i), 1)})
	}
	tl := usage.Timeline{First: at, Points: points}

	if _, measured := coresOver(tl, at.Add(4*time.Second), at.Add(11*time.Second)); measured {
		t.Error("a run of seven seconds, whole intervals covering five, was measured")
	}

	cores, measured := coresOver(tl, at.Add(4500*time.Millisecond), at.Add(100*time.Second))
	if !measured || cores != 0 {
		t.Errorf("a run idle inside its whole intervals: %v cores, measured %t; want 0, measured", cores, measured)
	}
}

// A GAP INSIDE A RUN COUNTS AGAINST ITS WHOLE INTERVALS (#519): their span may cover it while what the host
// saw of them does not.
func TestAGapInsideARunCountsAgainstIt(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	// A POINT EVERY FIVE SECONDS TO 210 S, but none from 100 S to 120 S, that interval unseen.
	var points []usage.Point
	for off := int64(0); off <= 210_000; off += 5000 {
		if off > 100_000 && off < 120_000 {
			continue
		}
		pt := usage.Point{OffsetMillis: off, CPUUsage: off * 1000}
		if off == 120_000 {
			pt.Gap = usage.GapMissedTick
		}
		points = append(points, pt)
	}
	tl := usage.Timeline{First: at, Points: points}

	if _, measured := coresOver(tl, at.Add(time.Second), at.Add(201*time.Second)); measured {
		t.Error("a run whose whole intervals the host saw 175 s of 200 was measured")
	}
}

// coresOver is runCores over what tl says of the window from from to to, as a row of it reads back.
func coresOver(tl usage.Timeline, from, to time.Time) (float64, bool) {
	rw := tl.RunWindowOf(from, to)

	return runCores(alloc.JobRunWindow{Readable: true, Span: rw.Span, Covered: rw.Covered, Inner: rw.Inner,
		InnerSpan: rw.InnerSpan, InnerCovered: rw.InnerCovered, InnerCPUMicros: rw.InnerCPUMicros})
}

// noDetails is a window with no run's detail.
type noDetails struct{}

func (noDetails) JobDetails(context.Context, time.Time, time.Time, func(*alloc.JobDetail) error) error {
	return nil
}

// TWO HOLDERS OF ONE NAME ARE TWO JOBS (#519): runs recorded under one repository name, workflow, job and
// tier but proved to two repositories by GitHub's ids are recommended apart, each holder's own runs alone.
func TestTwoHoldersOfOneNameAreTwoJobs(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC)
	run := func(lease string, ids alloc.RepositoryIDs) alloc.JobFact {
		return alloc.JobFact{LeaseID: lease, Repo: "acme/api", Tier: "small", JobName: "test",
			WorkflowRef: "acme/api/.github/workflows/ci.yml@refs/heads/main", Result: "succeeded",
			StartedAt: at, ResultAt: at.Add(time.Minute),
			Admission: alloc.JobRepository{Name: "acme/api", IDs: ids}}
	}
	old, later := alloc.RepositoryIDs{RepositoryID: 501, OwnerID: 10}, alloc.RepositoryIDs{RepositoryID: 777, OwnerID: 10}
	facts := []alloc.JobFact{run("l1", old), run("l2", old), run("l3", old), run("l4", later)}

	report, err := Build(t.Context(), noDetails{}, []config.Tier{{Label: "small"}}, facts, false, at.Add(-time.Hour),
		at.Add(time.Hour), nil)
	if err != nil {
		t.Fatal(err)
	}
	runs := map[alloc.RepositoryIDs]int{}
	for _, j := range report.Jobs {
		runs[j.Admission.IDs] += j.Samples + j.NoReport + j.NoSeries + j.Uncovered
	}
	if len(report.Jobs) != 2 || runs[old] != 3 || runs[later] != 1 {
		t.Errorf("two holders of acme/api = %d jobs, runs by holder %v; want two jobs, 3 runs and 1", len(report.Jobs),
			runs)
	}
}
