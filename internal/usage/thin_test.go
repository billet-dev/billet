package usage

import (
	"testing"
	"time"
)

// secondly is a series sampled once a second for d, each counter rising by one a second.
func secondly(d time.Duration) []Point {
	n := int(d / time.Second)
	out := make([]Point, 0, n+1)

	for i := 0; i <= n; i++ {
		v := int64(i)
		out = append(out, Point{OffsetMillis: v * 1000, CPUUsage: v, MemoryCurrent: 100 + v, DiskRead: v,
			DiskWrite: v, NetRx: v, NetTx: v, GuestCPU: v, VMMCPU: v, EnergyActive: v})
	}

	return out
}

// A SERIES IS KEPT AT A POINT EVERY FIVE SECONDS WITHIN ITS FIRST HOUR AND EVERY TEN AFTER (#519), its first
// and its last always kept, so every column's total is the one it ended at, and the gap of a point dropped
// carried on to the point kept after it.
func TestASeriesIsThinnedByItsAge(t *testing.T) {
	t.Parallel()

	points := secondly(2*time.Hour + 3*time.Second)
	points[7].Gap = GapMissedTick

	thinned := ThinByAge(points, RecordedEarly, RecordedLate, RecordedBoundary)

	if thinned[0].OffsetMillis != 0 {
		t.Fatalf("the first point kept is at %d ms; want the first sample", thinned[0].OffsetMillis)
	}
	if last := thinned[len(thinned)-1]; last != points[len(points)-1] {
		t.Errorf("the last point kept is %+v; want the series' last, %+v", last, points[len(points)-1])
	}

	for i := 1; i < len(thinned)-1; i++ {
		step, at := thinned[i].OffsetMillis-thinned[i-1].OffsetMillis, thinned[i].OffsetMillis
		want := int64(5000)
		if at >= time.Hour.Milliseconds() {
			want = 10000
		}

		if step != want {
			t.Fatalf("point %d at %d ms is %d ms after the one before; want %d", i, at, step, want)
		}
	}

	// 720 points in the first hour, the first sample among them, 360 in the second, and the last.
	if n := len(thinned); n != 720+360+1 {
		t.Errorf("%d points kept of %d; want %d", n, len(points), 720+360+1)
	}

	// THE GAP AT SEVEN SECONDS, DROPPED, IS THE POINT AT TEN SECONDS'.
	if thinned[2].OffsetMillis != 10000 || thinned[2].Gap != GapMissedTick {
		t.Errorf("the point at %d ms has gap %v; want the dropped point's gap carried to 10000 ms",
			thinned[2].OffsetMillis, thinned[2].Gap)
	}

	if short := ThinByAge(points[:2], RecordedEarly, RecordedLate, RecordedBoundary); len(short) != 2 {
		t.Errorf("two points thinned to %d; want both kept", len(short))
	}
}

// A RECORDED SERIES IS THINNED IN ITS OWN CODEC (#519), its start kept, and one that does not decode is left
// as it came, an error.
func TestARecordedSeriesIsThinnedInItsCodec(t *testing.T) {
	t.Parallel()

	first := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	points := secondly(10 * time.Minute)

	data, _, err := EncodeSeriesGaps(points, first, 1<<20)
	if err != nil {
		t.Fatal(err)
	}

	thinned, err := ThinRecorded(SeriesCodecGaps, data, 1<<20)
	if err != nil {
		t.Fatalf("ThinRecorded: %v", err)
	}

	tl, err := DecodeSeriesGaps(thinned)
	if err != nil {
		t.Fatalf("decode the thinned series: %v", err)
	}
	if !tl.First.Equal(first) || len(tl.Points) != 1+120 || tl.Points[len(tl.Points)-1] != points[len(points)-1] {
		t.Errorf("the thinned series starts %s with %d points ending %+v", tl.First, len(tl.Points),
			tl.Points[len(tl.Points)-1])
	}

	for _, codec := range []int{SeriesCodec, SeriesCodecClocked} {
		var raw []byte
		if codec == SeriesCodec {
			raw, _, err = EncodeSeries(points, 1<<20)
		} else {
			raw, _, err = EncodeSeriesAt(points, first, 1<<20)
		}
		if err != nil {
			t.Fatal(err)
		}

		out, err := ThinRecorded(codec, raw, 1<<20)
		if err != nil {
			t.Fatalf("codec %d: %v", codec, err)
		}

		var kept []Point
		if codec == SeriesCodec {
			kept, err = DecodeSeries(out)
		} else {
			var tl Timeline
			tl, err = DecodeSeriesAt(out)
			kept = tl.Points
		}
		if err != nil || len(kept) != 121 || kept[120] != points[600] {
			t.Errorf("codec %d thinned to %d points ending %+v (%v); want 121 ending %+v", codec, len(kept),
				kept[len(kept)-1], err, points[600])
		}
	}

	if _, err := ThinRecorded(SeriesCodecGaps, []byte("not a series"), 1<<20); err == nil {
		t.Error("a series that does not decode was thinned")
	}
	if _, err := ThinRecorded(99, data, 1<<20); err == nil {
		t.Error("an unknown codec was thinned")
	}
}

// A COUNTER THAT FELL IS KEPT WHERE IT FELL (#519): the sample before the fall, the one it fell into and the
// one after are kept, so a reader settling the series again marks the same two intervals, and no wider one.
func TestAFallIsKeptWhereItFell(t *testing.T) {
	t.Parallel()

	points := secondly(30 * time.Second)
	for i := range points {
		points[i].CPUUsage = int64(i) * 10
	}
	for i := 3; i < len(points); i++ {
		points[i].CPUUsage -= 25
	}

	kept := map[int64]bool{}
	for _, p := range ThinByAge(points, RecordedEarly, RecordedLate, RecordedBoundary) {
		kept[p.OffsetMillis] = true
	}

	for _, at := range []int64{2000, 3000, 4000} {
		if !kept[at] {
			t.Errorf("the point at %d ms, around the fall, was dropped; kept %v", at, kept)
		}
	}
	if kept[1000] || kept[6000] {
		t.Errorf("points away from the fall were kept: %v", kept)
	}
}

// A FALL BETWEEN TWO READINGS AT ONE OFFSET IS HELD TOO (#519): settle collapses them, the fall gone from the
// values, and its mark holds the samples around it; and a thinned series that does not fit its bound whole is
// left as it came, never halved past the points held.
func TestAFallAtOneOffsetIsHeldAndASeriesIsNeverHalved(t *testing.T) {
	t.Parallel()

	points := secondly(30 * time.Second)
	for i := range points {
		points[i].CPUUsage = int64(i) * 10
	}
	// 100 AND THEN 20 AT TWO SECONDS: the counter fell between two readings of one instant, and only
	// the CPU's, so no other column's fall marks the same points.
	dup := points[2]
	dup.CPUUsage = 100
	fell := append(append([]Point{}, points[:2]...), dup)
	fell = append(fell, points[2:]...)

	kept := map[int64]bool{}
	for _, p := range ThinByAge(fell, RecordedEarly, RecordedLate, RecordedBoundary) {
		kept[p.OffsetMillis] = true
	}
	for _, at := range []int64{1000, 2000, 3000} {
		if !kept[at] {
			t.Errorf("the point at %d ms, around a fall at one offset, was dropped; kept %v", at, kept)
		}
	}

	// IRREGULAR, so the series compresses little and half of it fits where the whole does not.
	irregular := secondly(10 * time.Minute)
	var cpu int64
	for i := range irregular {
		cpu += int64((i*i*7919)%100003) + 1
		irregular[i].CPUUsage, irregular[i].NetRx = cpu, cpu*3
	}
	first := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	data, _, err := EncodeSeriesGaps(irregular, first, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	whole, err := ThinRecorded(SeriesCodecGaps, data, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ThinRecorded(SeriesCodecGaps, data, len(whole)-1); err == nil {
		t.Error("a thinned series a byte past its bound was halved and kept; want it left as it came")
	}
}

// A GAP'S MARK IS NO FALL (#519): a series whose sampler missed some reads, marked with more than one
// cause, is thinned as any other; and a series of the codec with no gap column whose counter fell at
// one offset is left as it came, since nothing else would say it fell.
func TestAMarkIsNoFallAndACodecWithoutGapsKeepsItsFall(t *testing.T) {
	t.Parallel()

	points := secondly(5 * time.Minute)
	for i := 3; i < len(points); i += 3 {
		points[i].Gap = GapSeveral
	}
	if n := len(ThinByAge(points, RecordedEarly, RecordedLate, RecordedBoundary)); n > 70 {
		t.Errorf("a series marked every third point with no fall kept %d points of %d; want about 61",
			n, len(points))
	}

	plain := secondly(time.Minute)
	dup := plain[20]
	dup.CPUUsage = 1000
	fell := append(append(append([]Point{}, plain[:20]...), dup), plain[20:]...)
	data, _, err := EncodeSeries(fell, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ThinRecorded(SeriesCodec, data, 1<<20); err == nil {
		t.Error("a codec-1 series whose counter fell at one offset was thinned; want it left as it came")
	}
	data, _, err = EncodeSeries(plain, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ThinRecorded(SeriesCodec, data, 1<<20); err != nil {
		t.Errorf("a codec-1 series with no fall was not thinned: %v", err)
	}
}
