package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/joblog"
	"github.com/junioryono/billet/internal/jobrecord"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/state"
)

// fakeLogPlane is the nodes as the edge's log reader asks them, saying what it was asked.
type fakeLogPlane struct {
	asked []string
	res   nodeapi.LogReadResult
	err   error
}

func (p *fakeLogPlane) ReadJobLog(_ context.Context, node string, spec nodeapi.LogReadSpec) (nodeapi.LogReadResult,
	error,
) {
	p.asked = append(p.asked, fmt.Sprintf("%s %s %v %d", node, spec.Lease, spec.Ranges, spec.MaxBytes))

	return p.res, p.err
}

// THE EDGE'S LOG READER ADMITS THE JOB ON ITS OWN ROW FIRST, reads its steps from the index
// and its lines from the node that ran it, a node not connected being could-not-tell, and
// keeps no line outside the range asked for.
func TestTheEdgesLogReaderAdmitsTheJobThenReadsItsNode(t *testing.T) {
	t.Parallel()

	a, leaseID := jobOn(t)
	if err := a.RecordJobIdentity(t.Context(), leaseID, alloc.HistoryJob{JobID: "41", Owner: "acme",
		Repository: "api"}); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(t.TempDir(), "logindex")
	index, err := state.OpenLogIndex(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })

	for _, c := range []struct {
		first int64
		step  int64
		name  string
		n     int
	}{{0, 0, "", 2}, {2, 1, "Run tests", 3}} {
		chunk := &joblog.Chunk{Seq: uint64(c.first + 1), Step: c.step, StepName: c.name}
		for range c.n {
			chunk.Lines = append(chunk.Lines, joblog.Line{Text: "a line"})
		}
		if err := index.Add(t.Context(), state.LogIndexChunk{Lease: leaseID, FirstLine: c.first, Chunk: chunk,
			ReceivedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := index.Add(t.Context(), state.LogIndexChunk{Lease: "another-lease", Chunk: &joblog.Chunk{Seq: 1,
		Lines: []joblog.Line{{Text: "another job's"}}}, ReceivedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	plane := &fakeLogPlane{res: nodeapi.LogReadResult{Held: true, Lines: []nodeapi.LogLine{
		{Line: 2, AtMillis: 7, Text: "kept"}, {Line: 3, Text: "no stamp"}, {Line: 9, Text: "outside the range"}}}}
	logs := &edgeJobLogs{jobs: a, dir: dir, plane: plane}
	sees := func(repo string) bool { return repo == "acme/api" }
	blind := func(string) bool { return false }

	chunks, cut, err := logs.Chunks(t.Context(), leaseID, sees)
	if err != nil || cut || len(chunks) != 2 || chunks[1] != (api.LogChunk{FirstLine: 2, Lines: 3, Step: 1,
		StepName: "Run tests"}) {
		t.Fatalf("chunks = %+v, cut %v, %v", chunks, cut, err)
	}

	lines, err := logs.Lines(t.Context(), leaseID, sees, 2, 3)
	if err != nil || !lines.Held || len(lines.Lines) != 2 || *lines.Lines[0].AtMillis != 7 ||
		lines.Lines[1].AtMillis != nil {
		t.Fatalf("lines = %+v, %v; want lines 2 and 3 alone", lines, err)
	}
	if want := fmt.Sprintf("n1 %s [{2 3}] %d", leaseID, nodeapi.MaxLogReadBytes); len(plane.asked) != 1 ||
		plane.asked[0] != want {
		t.Errorf("the plane was asked %v; want %q", plane.asked, want)
	}

	// ANOTHER'S JOB, OR ONE NEVER ASSIGNED, IS READ NO FURTHER THAN ITS ROW.
	if _, _, err := logs.Chunks(t.Context(), leaseID, blind); !errors.Is(err, jobrecord.ErrNotAdmitted) {
		t.Errorf("chunks of a job not admitted: %v", err)
	}
	if _, err := logs.Lines(t.Context(), leaseID, blind, 0, 1); !errors.Is(err, jobrecord.ErrNotAdmitted) ||
		len(plane.asked) != 1 {
		t.Errorf("lines of a job not admitted: %v, the plane asked %d times", err, len(plane.asked))
	}
	if _, _, err := logs.Chunks(t.Context(), "0123456789abcdef0123456789abcdef", sees); !errors.Is(err,
		alloc.ErrLeaseNotFound) {
		t.Errorf("chunks of a lease never assigned: %v", err)
	}

	plane.err = fmt.Errorf("%w: node n1 is not registered", nodeplane.ErrNoNode)
	if _, err := logs.Lines(t.Context(), leaseID, sees, 0, 1); !errors.Is(err, api.ErrLogNodeAway) {
		t.Errorf("a node not connected: %v; want ErrLogNodeAway", err)
	}
}
