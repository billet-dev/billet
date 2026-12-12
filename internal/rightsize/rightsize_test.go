package rightsize

import (
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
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

	if _, measured := runCores(tl, at.Add(4*time.Second), at.Add(11*time.Second)); measured {
		t.Error("a run of seven seconds, whole intervals covering five, was measured")
	}

	cores, measured := runCores(tl, at.Add(4500*time.Millisecond), at.Add(100*time.Second))
	if !measured || cores != 0 {
		t.Errorf("a run idle inside its whole intervals: %v cores, measured %t; want 0, measured", cores, measured)
	}
}
