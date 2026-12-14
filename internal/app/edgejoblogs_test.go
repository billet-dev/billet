package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/joblog"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/state"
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

	// A NODE'S ANSWER HELD TO WHAT WAS ASKED: a line before the range, one after it, one again,
	// and one out of order are each dropped, and a count below zero is none.
	plane := &fakeLogPlane{res: nodeapi.LogReadResult{Held: true, Unreadable: -4, Lines: []nodeapi.LogLine{
		{Line: 1, Text: "before the range"}, {Line: 2, AtMillis: 7, Text: "kept"}, {Line: 2, Text: "again"},
		{Line: 3, Text: "no stamp"}, {Line: 2, Text: "out of order"}, {Line: 9, Text: "outside the range"}}}}
	logs := &edgeJobLogs{jobs: a, dir: dir, plane: plane}
	sees := func(j alloc.JobRepository) bool { return j.Name == "acme/api" }
	blind := func(alloc.JobRepository) bool { return false }

	chunks, cut, err := logs.Chunks(t.Context(), leaseID, sees)
	if err != nil || cut || len(chunks) != 2 || chunks[1] != (api.LogChunk{FirstLine: 2, Lines: 3, Step: 1,
		StepName: "Run tests"}) {
		t.Fatalf("chunks = %+v, cut %v, %v", chunks, cut, err)
	}

	lines, err := logs.Lines(t.Context(), leaseID, sees, 2, 3)
	if err != nil || !lines.Held || len(lines.Lines) != 2 || lines.Lines[0].Text != "kept" || *lines.Lines[0].AtMillis != 7 ||
		lines.Lines[1].Text != "no stamp" || lines.Lines[1].AtMillis != nil || lines.Unreadable != 0 {
		t.Fatalf("lines = %+v, %v; want lines 2 and 3 alone, once each, and no count below zero", lines, err)
	}
	if want := fmt.Sprintf("n1 %s [{2 3}] %d", leaseID, nodeapi.MaxLogReadBytes); len(plane.asked) != 1 ||
		plane.asked[0] != want {
		t.Errorf("the plane was asked %v; want %q", plane.asked, want)
	}

	// ANOTHER'S JOB, OR ONE NEVER ASSIGNED, IS READ NO FURTHER THAN ITS ROW: an index that is
	// not there would be ErrLogIndexAbsent had it been read first.
	unread := &edgeJobLogs{jobs: a, dir: filepath.Join(t.TempDir(), "absent"), plane: plane}
	if _, _, err := unread.Chunks(t.Context(), leaseID, blind); !errors.Is(err, jobrecord.ErrNotAdmitted) {
		t.Errorf("chunks of a job not admitted: %v", err)
	}
	if err := logs.Admit(t.Context(), leaseID, blind); !errors.Is(err, jobrecord.ErrNotAdmitted) {
		t.Errorf("admitting a job not admitted: %v", err)
	}
	if err := logs.Admit(t.Context(), leaseID, sees); err != nil {
		t.Errorf("admitting acme/api's job: %v", err)
	}
	if _, err := logs.Lines(t.Context(), leaseID, blind, 0, 1); !errors.Is(err, jobrecord.ErrNotAdmitted) ||
		len(plane.asked) != 1 {
		t.Errorf("lines of a job not admitted: %v, the plane asked %d times", err, len(plane.asked))
	}
	if _, _, err := logs.Chunks(t.Context(), "0123456789abcdef0123456789abcdef", sees); !errors.Is(err,
		alloc.ErrLeaseNotFound) {
		t.Errorf("chunks of a lease never assigned: %v", err)
	}

	// A CHUNK OF A DAY BEFORE THE JOB WAS ASSIGNED is no part of its log.
	if err := index.Add(t.Context(), state.LogIndexChunk{Lease: leaseID, FirstLine: 50, Chunk: &joblog.Chunk{Seq: 9,
		Lines: []joblog.Line{{Text: "from before"}}}, ReceivedAt: time.Now().Add(-72 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if chunks, _, err := logs.Chunks(t.Context(), leaseID, sees); err != nil || len(chunks) != 2 {
		t.Errorf("chunks = %+v, %v; want none from a day before the job", chunks, err)
	}

	// A CHUNK SHIPPED DAYS LATER, as a node ships again to a new index, is the job's.
	if err := index.Add(t.Context(), state.LogIndexChunk{Lease: leaseID, FirstLine: 5, Chunk: &joblog.Chunk{Seq: 10,
		Lines: []joblog.Line{{Text: "shipped again"}}}, ReceivedAt: time.Now().Add(72 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if chunks, _, err := logs.Chunks(t.Context(), leaseID, sees); err != nil || len(chunks) != 3 ||
		chunks[2].FirstLine != 5 {
		t.Errorf("chunks = %+v, %v; want the one shipped three days later too", chunks, err)
	}

	plane.err = fmt.Errorf("%w: node n1 is not registered", nodeplane.ErrNoNode)
	if _, err := logs.Lines(t.Context(), leaseID, sees, 0, 1); !errors.Is(err, api.ErrLogNodeAway) {
		t.Errorf("a node not connected: %v; want ErrLogNodeAway", err)
	}
}

// A JOB WHOSE REPOSITORY WAS NEVER RECORDED IS NOBODY'S, and one with no node recorded has
// no node to ask.
func TestTheEdgesLogReaderRefusesAJobWithNoRepositoryAndAsksNoNodeless(t *testing.T) {
	t.Parallel()

	a, leaseID := jobOn(t)
	plane := &fakeLogPlane{}
	logs := &edgeJobLogs{jobs: a, dir: filepath.Join(t.TempDir(), "absent"), plane: plane}
	everyone := func(alloc.JobRepository) bool { return true }

	if err := logs.Admit(t.Context(), leaseID, everyone); !errors.Is(err, jobrecord.ErrNotAdmitted) {
		t.Errorf("a job with no repository recorded, admitted by anyone: %v; want ErrNotAdmitted", err)
	}
	if _, err := logs.Lines(t.Context(), leaseID, everyone, 0, 1); !errors.Is(err, jobrecord.ErrNotAdmitted) ||
		len(plane.asked) != 0 {
		t.Errorf("its lines: %v, the plane asked %v", err, plane.asked)
	}
}

// THE LOGS ARE OFFERED WHERE A TIER KEEPS THEM AND THE NODE WIRE IS SERVED, and nowhere else,
// so a deployment that keeps none is told so rather than could-not-tell.
func TestJobsLogsAreOfferedOnlyWhereTheyAreKept(t *testing.T) {
	t.Parallel()

	kept := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()},
		Tiers: []config.Tier{{Label: "t", Logs: &config.TierLogs{Keep: true}}}}
	none := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}, Tiers: []config.Tier{{Label: "t"}}}
	plane := &nodeplane.Plane{}

	if _, ok := jobLogsOption(kept, nil, plane); !ok {
		t.Error("a tier keeps logs and the wire is served: no reader")
	}
	if _, ok := jobLogsOption(none, nil, plane); ok {
		t.Error("no tier keeps logs: a reader")
	}
	if _, ok := jobLogsOption(kept, nil, nil); ok {
		t.Error("no wire: a reader")
	}
}
