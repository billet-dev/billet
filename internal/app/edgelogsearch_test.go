package app

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/joblog"
	"github.com/junioryono/billet/internal/state"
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
	indexLines(t, index, "mine", 0, day.Add(-48*time.Hour), "error: before the window")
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
