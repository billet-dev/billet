package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/joblog"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/state"
)

// searchIndex is an index of lines under a directory of its own.
func searchIndex(t *testing.T) (*state.LogIndex, string) {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "logindex")
	index, err := state.OpenLogIndex(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })

	return index, dir
}

func indexLines(t *testing.T, index *state.LogIndex, lease string, first int64, at time.Time, lines ...string) {
	t.Helper()

	chunk := &joblog.Chunk{Seq: uint64(first + 1), Step: 1, StepName: "Test"}
	for _, l := range lines {
		chunk.Lines = append(chunk.Lines, joblog.Line{Text: l})
	}
	if err := index.Add(t.Context(), state.LogIndexChunk{Lease: lease, FirstLine: first, Chunk: chunk,
		ReceivedAt: at}); err != nil {
		t.Fatal(err)
	}
}

// THE EDGE'S SEARCH READS ITS LEASES' LINES AND NO OTHER'S: another lease's lines are found by
// nothing; a line a node shipped again on a later day counts once; a level narrows; a line that
// reached the control plane before the window is none of it; the count stops at its bound; and
// what it answers is held to its own bound of lines.
func TestTheEdgesSearchFindsItsLeasesLinesOnce(t *testing.T) {
	t.Parallel()

	index, dir := searchIndex(t)
	day := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	// ON THE WINDOW'S FIRST DAY, BEFORE ITS START: the day is read, and the line is none of it.
	indexLines(t, index, "mine", 0, day.Add(-25*time.Hour), "error: before the window")
	indexLines(t, index, "mine", 1, day, "error: one", "##[warning]error two", "fine")
	indexLines(t, index, "theirs", 0, day, "error: theirs", "error: theirs")
	// SHIPPED AGAIN THE NEXT DAY, as a node does to an index it has not reached.
	indexLines(t, index, "mine", 1, day.Add(24*time.Hour), "error: one")
	logs := &edgeJobLogs{dir: dir}

	search := func(spec api.LogSearchSpec) api.LogSearchFound {
		t.Helper()

		found, err := logs.Search(t.Context(), spec)
		if err != nil {
			t.Fatalf("Search(%+v): %v", spec, err)
		}

		return found
	}
	lines := func(f api.LogSearchFound) []int64 {
		var out []int64
		for _, h := range f.Hits {
			out = append(out, h.Line)
		}

		return out
	}

	mine := map[string]bool{"mine": true}
	since := day.Add(-24 * time.Hour)
	f := search(api.LogSearchSpec{Query: "error", Since: since, Leases: mine, MaxMatches: 100, MaxHits: 100})
	if f.Matches != 2 || f.Cut || !slices.Equal(lines(f), []int64{1, 2}) {
		t.Errorf("found %+v; want mine's two lines once each, the newest day first, whole", f)
	}
	for _, h := range f.Hits {
		if h.Lease != "mine" || h.StepName != "Test" {
			t.Errorf("a hit = %+v; want mine's, in its step", h)
		}
	}

	if f := search(api.LogSearchSpec{Query: "error", Since: since, Leases: mine, Level: "warning", MaxMatches: 100,
		MaxHits: 100}); f.Matches != 1 || f.Hits[0].Line != 2 || f.Hits[0].Level != "warning" {
		t.Errorf("warnings found %+v; want line 2", f)
	}
	if f := search(api.LogSearchSpec{Query: "error", Since: since, Leases: mine, MaxMatches: 1, MaxHits: 100}); f.Matches != 1 {
		t.Errorf("a bound of one match counted %d", f.Matches)
	}
	if f := search(api.LogSearchSpec{Query: "error", Since: since, Leases: mine, MaxMatches: 100, MaxHits: 1}); f.Matches != 2 ||
		len(f.Hits) != 1 {
		t.Errorf("a bound of one line answered %d of %d", len(f.Hits), f.Matches)
	}
	if f := search(api.LogSearchSpec{Query: "error", Since: since, Leases: map[string]bool{}, MaxMatches: 100,
		MaxHits: 100}); f.Matches != 0 {
		t.Errorf("no lease found %d", f.Matches)
	}

	// COUNTED BY STRETCH (#519): mine's lines reached it at noon on the day, the 25th of the window's
	// hours, and line 1 again at noon the next day, the 49th; a line shipped again counts once, in the
	// stretch of the copy the search reads first, the newest day's.
	f = search(api.LogSearchSpec{Query: "error", Since: since, Until: day.Add(25 * time.Hour), Bucket: time.Hour,
		Leases: mine, MaxMatches: 100, MaxHits: 100})
	if len(f.Counts) != 49 || f.Counts[24] != 1 || f.Counts[48] != 1 {
		t.Errorf("counts = %v; want 49 hours, line 2 in the 25th and line 1's newer copy in the 49th", f.Counts)
	}
	sum := 0
	for _, c := range f.Counts {
		sum += c
	}
	if sum != f.Matches {
		t.Errorf("the counts add up to %d, the matches %d", sum, f.Matches)
	}
}

// A WINDOW OLDER THAN THE FIRST DAY THE INDEX HOLDS is a cut: a retention or a new index left
// nothing of those days, which says nothing of what the jobs wrote then.
func TestTheEdgesSearchOfDaysTheIndexHoldsNoneOfIsCut(t *testing.T) {
	t.Parallel()

	index, dir := searchIndex(t)
	day := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	indexLines(t, index, "mine", 0, day, "error: one")
	logs := &edgeJobLogs{dir: dir}
	spec := api.LogSearchSpec{Query: "error", Leases: map[string]bool{"mine": true}, MaxMatches: 10, MaxHits: 10}

	spec.Since = day.Add(-time.Hour)
	if f, err := logs.Search(t.Context(), spec); err != nil || f.Cut || f.Matches != 1 {
		t.Errorf("a window from the index's first day: %+v, %v; want it whole", f, err)
	}
	spec.Since = day.Add(-24 * time.Hour)
	if f, err := logs.Search(t.Context(), spec); err != nil || !f.Cut || f.Matches != 1 {
		t.Errorf("a window from the day before the index's first: %+v, %v; want a cut", f, err)
	}
}

// A JOB'S LINES ARE ASKED OF ITS NODE BY NUMBER, IN ONE READ, and what it answers is held to them:
// a line not asked for, one again and one out of order are each dropped.
func TestTheEdgesReadOfNumberedLinesKeepsThoseAsked(t *testing.T) {
	t.Parallel()

	a, leaseID := jobOn(t)
	if err := a.RecordJobIdentity(t.Context(), leaseID, alloc.HistoryJob{JobID: "41", Owner: "acme",
		Repository: "api"}); err != nil {
		t.Fatal(err)
	}
	plane := &fakeLogPlane{res: nodeapi.LogReadResult{Held: true, Lines: []nodeapi.LogLine{
		{Line: 2, Text: "two"}, {Line: 3, Text: "not asked"}, {Line: 9, Text: "nine"}, {Line: 9, Text: "again"},
		{Line: 2, Text: "out of order"}}}}
	logs := &edgeJobLogs{jobs: a, plane: plane}

	got, err := logs.LinesAt(t.Context(), leaseID, func(j alloc.JobRepository) bool { return j.Name == "acme/api" }, []int64{2, 9})
	if err != nil || len(got.Lines) != 2 || got.Lines[0].Text != "two" || got.Lines[1].Text != "nine" {
		t.Fatalf("lines = %+v, %v; want 2 and 9 alone", got, err)
	}
	if want := fmt.Sprintf("n1 %s [{2 2} {9 9}] %d", leaseID, nodeapi.MaxLogReadBytes); len(plane.asked) != 1 ||
		plane.asked[0] != want {
		t.Errorf("the plane was asked %v; want %q", plane.asked, want)
	}
	if _, err := logs.LinesAt(t.Context(), leaseID, func(alloc.JobRepository) bool { return false }, []int64{2}); !errors.Is(err,
		jobrecord.ErrNotAdmitted) || len(plane.asked) != 1 {
		t.Errorf("a job not admitted: %v after %d reads; want refused before its node is asked", err, len(plane.asked))
	}
}

// A QUERY THE INDEX CANNOT SEARCH IS ErrLogQuery IN THE API'S WORDS, with why; NO INDEX IS
// ErrLogIndexAbsent; A CALLER GONE IS THEIR CONTEXT'S END; AND THE SEARCH'S OWN TIME RUN OUT IS A
// CUT, never a failure.
func TestTheEdgesSearchSaysEachWayItEnds(t *testing.T) {
	t.Parallel()

	index, dir := searchIndex(t)
	indexLines(t, index, "mine", 0, time.Now().UTC(), "error: one")
	logs := &edgeJobLogs{dir: dir}
	spec := api.LogSearchSpec{Query: "error", Since: time.Now().Add(-time.Hour), Leases: map[string]bool{"mine": true},
		MaxMatches: 10, MaxHits: 10}

	for _, q := range []string{"ab", `"unclosed`, "-error"} {
		s := spec
		s.Query = q
		if _, err := logs.Search(t.Context(), s); !errors.Is(err, api.ErrLogQuery) || errors.Is(err, state.ErrLogQuery) {
			t.Errorf("%q: %v; want the API's refusal of a query", q, err)
		}
		if err := logs.CheckQuery(q); !errors.Is(err, api.ErrLogQuery) {
			t.Errorf("checking %q: %v; want the API's refusal of a query", q, err)
		}
	}
	if err := logs.CheckQuery(`error "exit code"`); err != nil {
		t.Errorf("checking a query it can search: %v", err)
	}
	if _, err := logs.Search(t.Context(), spec); err != nil {
		t.Fatalf("a query it can search: %v", err)
	}

	absent := &edgeJobLogs{dir: filepath.Join(t.TempDir(), "absent")}
	if _, err := absent.Search(t.Context(), spec); !errors.Is(err, api.ErrLogIndexAbsent) {
		t.Errorf("no index: %v", err)
	}

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := logs.Search(gone, spec); !errors.Is(err, context.Canceled) {
		t.Errorf("a caller gone: %v", err)
	}

	late := &edgeJobLogs{dir: dir, searchBudget: time.Nanosecond}
	if f, err := late.Search(t.Context(), spec); err != nil || !f.Cut {
		t.Errorf("its own time run out: %+v, %v; want a cut, no failure", f, err)
	}
}
