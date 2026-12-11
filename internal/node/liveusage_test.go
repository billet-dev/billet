package node

import (
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/usage"
)

// liveMonitorFake is a sampler that measures the job of one instance name, and records
// which names it was asked for.
type liveMonitorFake struct {
	netMonitor
	measures string
	sum      usage.Summary
	asked    []string
}

func (m *liveMonitorFake) Live(key string) (usage.Summary, bool) {
	m.asked = append(m.asked, key)

	return m.sum, key == m.measures
}

func liveSummary() usage.Summary {
	first := time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC)
	sum := usage.Summary{First: first, Samples: 3, Interval: time.Second,
		Points: []usage.Point{{OffsetMillis: 0}, {OffsetMillis: 1000, CPUUsage: 400}, {OffsetMillis: 2000, CPUUsage: 900}}}
	sum.Measured.CPU, sum.Measured.Memory = true, true

	return sum
}

// A NODE ANSWERS WHAT ITS SAMPLER KEPT OF THE LEASE'S INSTANCE SO FAR (#1765): its points
// in the clocked encoding, how often it sampled, and what it could not read, by the
// usage report's words.
func TestARunningJobsUsageIsWhatTheSamplerKeptOfItsInstance(t *testing.T) {
	m := &liveMonitorFake{measures: "billet-lease-1", sum: liveSummary()}
	r := &Runner{monitor: m}

	res, err := r.ReadJobUsage(t.Context(), nodeapi.UsageReadSpec{Lease: "lease-1"})
	if err != nil {
		t.Fatalf("ReadJobUsage: %v", err)
	}
	if !slices.Equal(m.asked, []string{"billet-lease-1"}) {
		t.Errorf("the sampler was asked for %v, want the lease's instance", m.asked)
	}
	if !res.Measuring || res.IntervalMillis != 1000 || res.Samples != 3 {
		t.Fatalf("answer = %+v, want measuring, every 1000 ms, 3 samples", res)
	}
	want := []string{alloc.UsageEnergy, alloc.UsageIO, alloc.UsageNet, alloc.UsageOOM, alloc.UsagePressure,
		alloc.UsageThreads}
	slices.Sort(want)
	if !slices.Equal(res.Unmeasured, want) {
		t.Errorf("unmeasured = %v, want %v", res.Unmeasured, want)
	}
	tl, err := usage.DecodeSeriesGaps(res.Series)
	if err != nil {
		t.Fatalf("the series does not decode: %v", err)
	}
	if !tl.First.Equal(liveSummary().First) || len(tl.Points) != 3 || tl.Points[2].CPUUsage != 900 {
		t.Errorf("decoded %s with %+v, want the sampler's three points from its first", tl.First, tl.Points)
	}
}

// A LEASE THE NODE IS NOT MEASURING, AND A NODE WHOSE SAMPLER CANNOT SAY, ANSWER NOT
// MEASURING, never a job that used nothing; a read naming no lease is an error.
func TestALeaseTheNodeIsNotMeasuringIsSaidSo(t *testing.T) {
	for name, monitor := range map[string]JobMonitor{
		"another lease":     &liveMonitorFake{measures: "billet-lease-2", sum: liveSummary()},
		"no live read":      netMonitor{},
		"no points yet":     &liveMonitorFake{measures: "billet-lease-1"},
		"no sampler at all": nil,
	} {
		t.Run(name, func(t *testing.T) {
			r := &Runner{monitor: monitor}
			res, err := r.ReadJobUsage(t.Context(), nodeapi.UsageReadSpec{Lease: "lease-1"})
			if err != nil {
				t.Fatalf("ReadJobUsage: %v", err)
			}
			if res.Measuring || len(res.Series) != 0 || res.Samples != 0 {
				t.Errorf("answer = %+v, want not measuring and nothing else", res)
			}
		})
	}

	r := &Runner{monitor: &liveMonitorFake{measures: "billet-", sum: liveSummary()}}
	if _, err := r.ReadJobUsage(t.Context(), nodeapi.UsageReadSpec{}); err == nil {
		t.Error("a read naming no lease was answered")
	}
}
