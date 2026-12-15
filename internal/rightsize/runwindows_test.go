package rightsize

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/usage"
)

// windowStore is a ledger of kept series, read in lease order after a cursor as the allocator reads them,
// and the run windows written beside them.
type windowStore struct {
	series []alloc.PendingRunWindow
	kept   map[string]alloc.LeaseRunWindow
	writes int
	reads  int
	failAt int
}

func (s *windowStore) RunWindowsDue(_ context.Context, after string, limit int) (alloc.RunWindowPage, error) {
	s.reads++
	var (
		out  []alloc.PendingRunWindow
		last string
		seen int
	)
	for i := range s.series {
		p := &s.series[i]
		if p.LeaseID <= after || seen == limit {
			continue
		}
		seen++
		last = p.LeaseID
		if _, ok := s.kept[p.LeaseID]; !ok {
			out = append(out, *p)
		}
	}

	return alloc.RunWindowPage{Due: out, Last: last, End: seen < limit}, nil
}

func (s *windowStore) RecordJobRunWindows(_ context.Context, rows []alloc.LeaseRunWindow) (int, error) {
	s.writes++
	if s.writes == s.failAt {
		return 0, errors.New("the writer slot is held")
	}
	if len(rows) > alloc.MaxRunWindowBatch {
		return 0, fmt.Errorf("a batch of %d", len(rows))
	}
	for _, r := range rows {
		s.kept[r.LeaseID] = r
	}

	return len(rows), nil
}

// aSeries is a run's series as the ledger keeps it: a point every five seconds for ten minutes, one core
// busy throughout.
func aSeries(t *testing.T, at time.Time) (int, []byte) {
	t.Helper()

	var points []usage.Point
	for i := range 121 {
		points = append(points, usage.Point{OffsetMillis: int64(i) * 5000, CPUUsage: int64(i) * 5_000_000})
	}
	data, _, err := usage.EncodeSeriesGaps(points, at, 1<<20)
	if err != nil {
		t.Fatalf("encode a series: %v", err)
	}

	return usage.SeriesCodecGaps, data
}

// due is n series whose run window is due, each a run from a minute into its series to a minute before its
// end.
func due(t *testing.T, n int) []alloc.PendingRunWindow {
	t.Helper()

	at := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	codec, data := aSeries(t, at)
	out := make([]alloc.PendingRunWindow, 0, n)
	for i := range n {
		from, to := at.Add(time.Minute), at.Add(9*time.Minute)
		out = append(out, alloc.PendingRunWindow{LeaseID: fmt.Sprintf("%032x", i),
			StartedAt: from.Format(time.RFC3339Nano), ResultAt: to.Format(time.RFC3339Nano), From: from, To: to,
			Codec: codec, Data: data})
	}

	return out
}

// A ROW IS WHAT THE SERIES SAYS, BY THE ONE DERIVATION A READ OF THE SERIES MAKES: the figures the timeline
// gives the window, and a series this binary cannot place on the host's clock unreadable, with none.
func TestARunWindowIsWhatItsSeriesSays(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	codec, data := aSeries(t, at)
	from, to := at.Add(time.Minute), at.Add(9*time.Minute)

	got := RunWindowOf(codec, data, from, to)
	tl, err := usage.TimelineOf(codec, data)
	if err != nil {
		t.Fatalf("TimelineOf: %v", err)
	}
	rw := tl.RunWindowOf(from, to)
	want := alloc.JobRunWindow{Readable: true, Span: rw.Span, Covered: rw.Covered, Inner: rw.Inner,
		InnerSpan: rw.InnerSpan, InnerCovered: rw.InnerCovered, InnerCPUMicros: rw.InnerCPUMicros}
	if got != want || got.Span != 8*time.Minute || !got.Inner || got.InnerCPUMicros != 480_000_000 {
		t.Errorf("RunWindowOf = %+v, want %+v: eight minutes, every one of them a core busy", got, want)
	}
	if cores, measured := runCores(got); !measured || cores != 1 {
		t.Errorf("runCores = %v, %t; want one core, measured", cores, measured)
	}

	if got := RunWindowOf(codec+100, data, from, to); got != (alloc.JobRunWindow{}) {
		t.Errorf("a codec this binary does not know derived %+v, want unreadable", got)
	}
}

// A PASS READS AT MOST ITS PAGES AND SAYS WHERE THE NEXT STARTS; RUN TO ITS END IT SAYS NONE: every series
// is kept once, a batch a page, and none past the last.
func TestAPassReadsItsPagesAndSaysWhereTheNextStarts(t *testing.T) {
	t.Parallel()

	store := &windowStore{series: due(t, RunWindowPage*2+3), kept: map[string]alloc.LeaseRunWindow{}}

	next, tally, err := DeriveRunWindows(t.Context(), store, "", 1)
	if err != nil || next != store.series[RunWindowPage-1].LeaseID ||
		tally != (RunWindowTally{Due: RunWindowPage, Kept: RunWindowPage}) {
		t.Fatalf("one page = %q, %+v, %v; want the first page's last lease and its rows kept", next, tally, err)
	}

	next, tally, err = DeriveRunWindows(t.Context(), store, next, 0)
	if err != nil || next != "" || tally.Kept != RunWindowPage+3 || store.writes != 3 || store.reads != 3 {
		t.Fatalf("to the end = %q, %+v, %v after %d writes; want none next, the rest kept, a write a page", next,
			tally, err, store.writes)
	}
	for _, p := range store.series {
		got, ok := store.kept[p.LeaseID]
		if !ok || got.StartedAt != p.StartedAt || got.ResultAt != p.ResultAt ||
			got.Window != RunWindowOf(p.Codec, p.Data, p.From, p.To) {
			t.Fatalf("lease %s kept %+v (%t)", p.LeaseID, got, ok)
		}
	}

	next, tally, err = DeriveRunWindows(t.Context(), store, "", 0)
	if err != nil || next != "" || tally != (RunWindowTally{}) {
		t.Errorf("a pass with nothing due = %q, %+v, %v; want nothing", next, tally, err)
	}
}

// WHAT CANNOT BE DERIVED IS SKIPPED, NEVER THE BATCH IT IS IN: a series the ledger does not hold as base64,
// a window this binary cannot read, and a lease the record cannot hold keep none, and their neighbours are
// kept.
func TestWhatCannotBeDerivedIsSkippedAndItsNeighboursKept(t *testing.T) {
	t.Parallel()

	store := &windowStore{series: due(t, 6), kept: map[string]alloc.LeaseRunWindow{}}
	store.series[1].Unreadable, store.series[1].Data = true, nil
	store.series[2].From = time.Time{}
	store.series[3].To = time.Time{}
	store.series[4].ResultAt = "has a space"

	_, tally, err := DeriveRunWindows(t.Context(), store, "", 0)
	if err != nil || tally != (RunWindowTally{Due: 6, Kept: 2, Skipped: 4}) {
		t.Fatalf("DeriveRunWindows = %+v, %v; want two kept and four skipped", tally, err)
	}
	for i, p := range store.series {
		if _, ok := store.kept[p.LeaseID]; ok != (i == 0 || i == 5) {
			t.Errorf("series %d kept %t", i, ok)
		}
	}
}

// A WRITE THAT FAILS STOPS THE PASS WHERE IT WAS: the cursor it answers is the page that failed, so the next
// pass reads it again, and the tally says what was kept before it.
func TestAPassWhoseWriteFailsStopsWhereItWas(t *testing.T) {
	t.Parallel()

	store := &windowStore{series: due(t, RunWindowPage*3), kept: map[string]alloc.LeaseRunWindow{}, failAt: 2}

	next, tally, err := DeriveRunWindows(t.Context(), store, "", 0)
	if err == nil || next != store.series[RunWindowPage-1].LeaseID || tally.Kept != RunWindowPage {
		t.Fatalf("DeriveRunWindows = %q, %+v, %v; want the failed write, the first page's last lease and its "+
			"rows kept", next, tally, err)
	}

	if next, _, err := DeriveRunWindows(t.Context(), store, next, 0); err != nil || next != "" {
		t.Fatalf("the next pass = %q, %v; want it to the end", next, err)
	}
	if len(store.kept) != len(store.series) {
		t.Errorf("kept %d, want all %d", len(store.kept), len(store.series))
	}
}

// A PASS STOPPED MID-PAGE KEEPS NOTHING OF THAT PAGE and answers the cursor before it, so the next pass reads it
// again.
func TestAPassStoppedMidPageKeepsNothingOfIt(t *testing.T) {
	t.Parallel()

	store := &windowStore{series: due(t, RunWindowPage*2), kept: map[string]alloc.LeaseRunWindow{}}
	ctx, cancel := context.WithCancel(t.Context())
	stopping := &stopAfter{windowStore: store, pages: 2, cancel: cancel}

	next, tally, err := DeriveRunWindows(ctx, stopping, "", 0)
	if !errors.Is(err, context.Canceled) || next != store.series[RunWindowPage-1].LeaseID ||
		tally.Kept != RunWindowPage || len(store.kept) != RunWindowPage {
		t.Fatalf("a pass stopped during its second page = %q, %+v, %v, %d kept; want the first page's cursor and "+
			"its rows alone", next, tally, err, len(store.kept))
	}
}

// stopAfter cancels its pass once it has handed out pages pages.
type stopAfter struct {
	*windowStore
	pages  int
	cancel context.CancelFunc
}

func (s *stopAfter) RunWindowsDue(ctx context.Context, after string, limit int) (alloc.RunWindowPage, error) {
	page, err := s.windowStore.RunWindowsDue(ctx, after, limit)
	s.pages--
	if s.pages == 0 {
		s.cancel()
	}

	return page, err
}

// A PASS THAT READS A SHORT LAST PAGE IS AT THE END, and answers the first series as where the next starts,
// without reading the empty suffix past it: a job made due behind the cursor waits no extra pass.
func TestAShortLastPageEndsThePass(t *testing.T) {
	t.Parallel()

	store := &windowStore{series: due(t, RunWindowPage+3), kept: map[string]alloc.LeaseRunWindow{}}
	next, tally, err := DeriveRunWindows(t.Context(), store, "", 2)
	if err != nil || next != "" || tally.Kept != RunWindowPage+3 || store.reads != 2 {
		t.Fatalf("a pass over a page and a short one = %q, %+v, %v in %d reads; want the end after two reads",
			next, tally, err, store.reads)
	}
}

// A PASS STOPPED AS A CAUGHT-UP LAST PAGE COMES BACK IS STOPPED, never done: with nothing due on it, nothing
// else would notice, and the cursor would go back to the first series as though the pass had ended.
func TestAPassStoppedOnACaughtUpLastPageIsStopped(t *testing.T) {
	t.Parallel()

	store := &windowStore{series: due(t, 3), kept: map[string]alloc.LeaseRunWindow{}}
	for _, p := range store.series {
		store.kept[p.LeaseID] = alloc.LeaseRunWindow{LeaseID: p.LeaseID}
	}
	ctx, cancel := context.WithCancel(t.Context())
	stopping := &stopAfter{windowStore: store, pages: 1, cancel: cancel}

	next, _, err := DeriveRunWindows(ctx, stopping, "", 0)
	if !errors.Is(err, context.Canceled) || next != "" || store.writes != 0 {
		t.Errorf("a pass stopped on its last page = %q, %v after %d writes; want it stopped where it began",
			next, err, store.writes)
	}
}

// THE RUN'S OWN COVERAGE IS A CHECK OF ITS OWN (Codex, 2026-12-15): a counter that resets can leave the
// window's covered time short while the whole intervals inside it are covered, so the inner coverage does
// not imply the outer. A disk counter that falls at 11 ms and would overflow at 1 s leaves 9 ms of a 999 ms
// run covered and 988 ms of its inner intervals.
func TestARunsOwnCoverageIsCheckedApart(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	tl := usage.Timeline{First: at, Points: []usage.Point{
		{OffsetMillis: 0, DiskRead: 0},
		{OffsetMillis: 10, DiskRead: math.MaxInt64},
		{OffsetMillis: 11, DiskRead: 0},
		{OffsetMillis: 12, DiskRead: 0},
		{OffsetMillis: 1000, DiskRead: math.MaxInt64},
	}}
	rw := tl.RunWindowOf(at.Add(time.Millisecond), at.Add(1000*time.Millisecond))
	limit := time.Duration(rightsizeCoverage * float64(rw.Span))
	if rw.Span != 999*time.Millisecond || rw.Covered >= limit || rw.InnerCovered < limit {
		t.Fatalf("the fixture's window reads %+v; want its own coverage short and its inner intervals' not", rw)
	}
	if cores, measured := runCores(alloc.JobRunWindow{Readable: true, Span: rw.Span, Covered: rw.Covered,
		Inner: rw.Inner, InnerSpan: rw.InnerSpan, InnerCovered: rw.InnerCovered,
		InnerCPUMicros: rw.InnerCPUMicros}); measured {
		t.Errorf("a run whose own coverage is %v of %v was measured at %v cores", rw.Covered, rw.Span, cores)
	}
}
