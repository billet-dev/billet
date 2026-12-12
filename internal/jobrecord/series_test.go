package jobrecord

import (
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/usage"
)

// A JOB'S SERIES IS ITS TIMELINE THINNED TO A BOUND, every total kept, a gap named
// on the point kept after it, its start on the host's clock and the groups its
// host did not measure said; one with no samples says why.
func TestASeriesIsItsTimelineThinnedWithEveryTotalKept(t *testing.T) {
	first := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	points := make([]usage.Point, 5000)
	for i := range points {
		points[i] = usage.Point{OffsetMillis: int64(i) * 1000, CPUUsage: int64(i) * 7, MemoryCurrent: int64(i % 3),
			DiskRead: int64(i) * 2, DiskWrite: int64(i) * 11, NetRx: int64(i) * 3, NetTx: int64(i) * 5}
	}
	points[2501].Gap = usage.GapSlowRead
	measured := &alloc.RecordedUsage{JobUsage: alloc.JobUsage{Unmeasured: []string{"io"}, IntervalMillis: 1000}}

	s := SeriesOf(&usage.Timeline{First: first, Points: points}, "", measured)
	if s.Unavailable != "" || !s.StartedAt.Equal(first) || s.Samples != 5000 || s.IntervalMillis != 1000 ||
		len(s.Unmeasured) != 1 || s.Unmeasured[0] != "io" {
		t.Fatalf("series = %+v", s)
	}
	if len(s.Points) == 0 || len(s.Points) > MaxSeriesPoints {
		t.Fatalf("%d points; want at most %d", len(s.Points), MaxSeriesPoints)
	}
	last := s.Points[len(s.Points)-1]
	if (last != SeriesPoint{OffsetMillis: 4_999_000, CPUMicros: 4999 * 7, MemoryBytes: 4999 % 3, DiskReadBytes: 4999 * 2,
		DiskWriteBytes: 4999 * 11, NetRxBytes: 4999 * 3, NetTxBytes: 4999 * 5}) {
		t.Errorf("last = %+v; want the timeline's own last, every column its own", last)
	}
	named := 0
	for _, p := range s.Points {
		if p.Gap == usage.GapSlowRead.String() {
			named++
		} else if p.Gap != "" {
			t.Errorf("a point names %q", p.Gap)
		}
	}
	if named != 1 {
		t.Errorf("%d points name the slow read; want one", named)
	}

	for name, tc := range map[string]struct {
		tl   *usage.Timeline
		why  string
		want string
	}{
		"no series":  {nil, "no usage report was recorded", "no usage report was recorded"},
		"no samples": {&usage.Timeline{First: first}, "", "the usage report came with no samples"},
	} {
		got := SeriesOf(tc.tl, tc.why, nil)
		if got.Unavailable != tc.want || len(got.Points) != 0 || !got.StartedAt.IsZero() || got.Samples != 0 {
			t.Errorf("%s: %+v; want why, %q", name, got, tc.want)
		}
	}
}

// A SERIES THAT COULD NOT BE READ BACK IS SAID IN ONE CLOSED SENTENCE to a reader
// who is not an operator, never the decoder's words; the record's own reasons
// are said as they are.
func TestAReaderIsToldWhyInTheRecordsWordsAlone(t *testing.T) {
	rec := alloc.JobRecord{DetailRetiredAt: "2026-12-01T00:00:00Z", SeriesRetiredAt: "2026-12-10T00:00:00Z"}
	for why, want := range map[string]string{
		"":                                     "",
		"no usage report was recorded":         "no usage report was recorded",
		"the usage report came with no series": "the usage report came with no series",
		SeriesRetired(rec):                     SeriesRetired(rec),
		SeriesGoneWithDetail(rec):              SeriesGoneWithDetail(rec),
		`the usage series could not be decoded: "flate: corrupt input before offset 12"`: "the usage series could not be read back",
		"the series was recorded without its start on the host's clock":                  "the usage series could not be read back",
	} {
		if got := readerWhy(why, rec); got != want {
			t.Errorf("readerWhy(%q) = %q; want %q", why, got, want)
		}
	}
}
