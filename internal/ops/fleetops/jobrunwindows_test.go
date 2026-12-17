package fleetops

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
)

// A KEPT RUN WINDOW IS READ AS ITS SERIES WOULD BE (#2104): the backfill, by rightsize's own derivation,
// leaves every figure the recommendation rests on as it was, for runs the series measures and runs it
// does not, and a second run finds nothing due.
func TestTheBackfillLeavesTheRecommendationAsTheSeriesMadeIt(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		adjust func(int, *fixedJob)
		// kept is how many rows the backfill keeps, and noSeries how many runs the report counts with no series.
		kept, noSeries int
	}{
		"covered": {nil, 40, 0},
		"short":   {func(_ int, j *fixedJob) { j.ran = 25 * time.Second }, 40, 0},
		"partly":  {func(_ int, j *fixedJob) { j.cover = 0.85 }, 40, 0},
		"mixed": {func(i int, j *fixedJob) {
			switch i % 4 {
			case 0:
				j.cover = 0.5
			case 1:
				j.series = nil
			case 2:
				j.outside = fraction(0.95)
			}
		}, 30, 10},
		"busy around it": {func(_ int, j *fixedJob) { j.outside = fraction(1) }, 40, 0},
		// A SERIES NO BUILD DECODES, its bytes still there, is kept as unreadable and counted as none, as before.
		"undecodable": {func(i int, j *fixedJob) {
			if i%5 == 0 {
				j.seriesCodec = 99
			}
		}, 40, 8},
	} {
		a := fixedAllocator(t, runsOf("test", 40, 0.62, 0.10, 2.0, tc.adjust))
		before := rightsizeOf(t, a)
		if before.NoSeries != tc.noSeries {
			t.Fatalf("%s: the report counts %d runs with no series, want %d", name, before.NoSeries, tc.noSeries)
		}

		var out bytes.Buffer
		if err := backfillRunWindows(t.Context(), a, &out); err != nil {
			t.Fatalf("%s: backfillRunWindows: %v", name, err)
		}
		if want := fmt.Sprintf("read %d series whose run window was due; kept %d\n", tc.kept, tc.kept); out.String() != want {
			t.Errorf("%s: the backfill said %q, want %q", name, out.String(), want)
		}
		page, err := a.RunWindowsDue(t.Context(), "", 100)
		pending := page.Due
		if err != nil || len(pending) != 0 {
			t.Fatalf("%s: %d series are still due (%v)", name, len(pending), err)
		}

		if after := rightsizeOf(t, a); !reflect.DeepEqual(after, before) {
			t.Errorf("%s: after the backfill the job reads\n%+v\nwant, as the series read it,\n%+v", name, after,
				before)
		}

		out.Reset()
		if err := backfillRunWindows(t.Context(), a, &out); err != nil || !strings.Contains(out.String(),
			"read 0 series whose run window was due; kept 0") {
			t.Errorf("%s: a second run said %q (%v), want nothing due", name, out.String(), err)
		}
	}
}

// A KEPT RUN WINDOW IS WHAT IS READ, NOT THE SERIES BESIDE IT: every series says its job used 10% of its
// vCPUs, every row 90%, and the report reads 90%.
func TestAKeptRunWindowIsReadInPlaceOfItsSeries(t *testing.T) {
	t.Parallel()

	a := fixedAllocator(t, runsOf("test", 40, 0.10, 0.10, 2.0, nil))
	if busy := rightsizeOf(t, a).BusyP90; busy == nil || *busy > 0.11 {
		t.Fatalf("before any row the job reads %v busy, want its series' 10%%", busy)
	}

	page, err := a.RunWindowsDue(t.Context(), "", 100)
	pending := page.Due
	if err != nil || len(pending) != 40 {
		t.Fatalf("RunWindowsDue = %d, %v; want the 40 runs", len(pending), err)
	}
	rows := make([]alloc.LeaseRunWindow, 0, len(pending))
	for _, p := range pending {
		span := p.To.Sub(p.From)
		rows = append(rows, alloc.LeaseRunWindow{LeaseID: p.LeaseID, StartedAt: p.StartedAt, ResultAt: p.ResultAt,
			Window: alloc.JobRunWindow{Readable: true, Span: span, Covered: span, Inner: true, InnerSpan: span,
				InnerCovered: span, InnerCPUMicros: int64(0.9 * 4 * float64(span.Microseconds()))}})
	}
	if n, err := a.RecordJobRunWindows(t.Context(), rows); err != nil || n != len(rows) {
		t.Fatalf("RecordJobRunWindows = %d, %v", n, err)
	}

	job := rightsizeOf(t, a)
	if job.Samples != 40 || job.BusyP90 == nil || *job.BusyP90 < 0.899 || *job.BusyP90 > 0.901 {
		t.Errorf("read %d runs at %v busy, want the 40 rows' 90%%", job.Samples, job.BusyP90)
	}
}
