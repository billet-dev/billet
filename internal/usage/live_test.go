package usage

import (
	"slices"
	"testing"
	"time"
)

// measured runs a monitor over a reference VM for three ticks, asking live between
// each when asks is set.
func measured(t *testing.T, asks bool) *Monitor {
	t.Helper()

	tr, target := referenceVM(t)
	now := time.Date(2026, 10, 16, 9, 0, 0, 0, time.UTC)
	m := runMonitor(t, tr.root, Options{Interval: time.Second, Now: func() time.Time { return now }})
	m.Start("vm", target, 8)
	for range 3 {
		now = now.Add(time.Second)
		m.Tick()
		if asks {
			m.Live("vm")
		}
	}

	return m
}

func offsetsOf(points []Point) []int64 {
	out := make([]int64, 0, len(points))
	for _, p := range points {
		out = append(out, p.OffsetMillis)
	}

	return out
}

// A LIVE READ IS THE POINTS KEPT SO FAR (#1765): no point at the moment it was asked,
// which no sample took, and the clock the series began at.
func TestALiveReadIsThePointsKeptSoFar(t *testing.T) {
	m := measured(t, false)

	s, ok := m.Live("vm")
	if !ok {
		t.Fatal("no live read of a measured job")
	}
	if want := []int64{0, 1000, 2000, 3000}; !slices.Equal(offsetsOf(s.Points), want) {
		t.Errorf("offsets = %v, want the four samples taken and nothing at the read", offsetsOf(s.Points))
	}
	if start := time.Date(2026, 10, 16, 9, 0, 0, 0, time.UTC); !s.First.Equal(start) {
		t.Errorf("the series begins at %s, want %s", s.First, start)
	}
	if !s.Measured.CPU || !s.Measured.Memory {
		t.Errorf("measured = %+v, want cpu and memory read from the reference VM", s.Measured)
	}

	if _, ok := m.Live("another"); ok {
		t.Error("a live read of a job the monitor does not measure answered")
	}
}

// A LIVE READ CHANGES NOTHING: what it answers is a copy, and the job's final summary is
// the one a monitor nobody asked would have given.
func TestALiveReadChangesNothingTheJobKeeps(t *testing.T) {
	asked := measured(t, true)
	quiet := measured(t, false)

	s, ok := asked.Live("vm")
	if !ok {
		t.Fatal("no live read of a measured job")
	}
	for i := range s.Points {
		s.Points[i].OffsetMillis = -1
	}
	again, _ := asked.Live("vm")
	if want := []int64{0, 1000, 2000, 3000}; !slices.Equal(offsetsOf(again.Points), want) {
		t.Errorf("after the reader changed its copy, a live read answers %v, want %v", offsetsOf(again.Points), want)
	}

	a, okA := asked.Final("vm")
	q, okQ := quiet.Final("vm")
	if !okA || !okQ {
		t.Fatal("no final summary")
	}
	if !slices.Equal(offsetsOf(a.Points), offsetsOf(q.Points)) || a.Samples != q.Samples {
		t.Errorf("a job read live ends with %v (%d samples), one never read with %v (%d samples)",
			offsetsOf(a.Points), a.Samples, offsetsOf(q.Points), q.Samples)
	}
}
