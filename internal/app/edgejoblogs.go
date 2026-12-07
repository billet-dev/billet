package app

import (
	"context"
	"errors"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/jobrecord"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/state"
)

// The edge's reads of a job's chunks: at most maxLogChunks of them, and the days after its
// lease's end a node may still ship one, which a re-ship after a restart can be.
const (
	maxLogChunks   = 20_000
	logShipsBehind = 48 * time.Hour
)

// jobLogsOption is the API's reader of jobs' logs where this control plane keeps them, and
// none elsewhere, so the API answers that it keeps none (501) rather than could-not-tell for
// an index that was never made. A nil plane is no reader, never a typed nil one.
func jobLogsOption(cfg *config.Config, a *alloc.Allocator, plane *nodeplane.Plane) (api.Option, bool) {
	if plane == nil || !cfg.KeepsJobLogs() {
		return nil, false
	}

	return api.WithJobLogs(&edgeJobLogs{jobs: a, dir: LogIndexDir(cfg), plane: plane}), true
}

// jobLogPlane is what the API's reads of a job's lines ask of the nodes.
type jobLogPlane interface {
	ReadJobLog(ctx context.Context, nodeName string, spec nodeapi.LogReadSpec) (nodeapi.LogReadResult, error)
}

var _ jobLogPlane = (*nodeplane.Plane)(nil)

// edgeJobLogs is the API's jobs' logs (#534, ADR-031): a job's steps from this control
// plane's log index, its lines from the node that ran it, as `billet logs search` reads
// them, each only once the job's own row is admitted on its repository.
type edgeJobLogs struct {
	jobs  *alloc.Allocator
	dir   string
	plane jobLogPlane
}

// admitted is the job of lease, read afresh, once admit says its repository may be seen. A
// job whose repository was never recorded is nobody's.
func (l *edgeJobLogs) admitted(ctx context.Context, lease string, admit func(string) bool) (alloc.JobRecord, error) {
	job, err := l.jobs.Job(ctx, lease)
	if err != nil {
		return alloc.JobRecord{}, err
	}

	if job.Repo == "" || !admit(job.Repo) {
		return alloc.JobRecord{}, jobrecord.ErrNotAdmitted
	}

	return job, nil
}

// Admit reads the job's row and admits it.
func (l *edgeJobLogs) Admit(ctx context.Context, lease string, admit func(string) bool) error {
	_, err := l.admitted(ctx, lease, admit)

	return err
}

// Chunks is the job's chunks from the index, from the day it was assigned, since a chunk
// reaches the index no earlier than its job runs, to logShipsBehind after its lease's end.
// A time the ledger wrote that cannot be read bounds nothing.
func (l *edgeJobLogs) Chunks(ctx context.Context, lease string, admit func(string) bool) ([]api.LogChunk, bool, error) {
	job, err := l.admitted(ctx, lease, admit)
	if err != nil {
		return nil, false, err
	}

	since, err := time.Parse(time.RFC3339Nano, job.QueuedAt)
	if err != nil {
		since = time.Time{}
	}

	var until time.Time
	if finished, err := time.Parse(time.RFC3339Nano, job.FinishedAt); err == nil {
		until = finished.Add(logShipsBehind)
	}

	chunks, cut, err := state.ReadLogIndexLease(ctx, l.dir, lease, since, until, maxLogChunks)
	if err != nil {
		return nil, false, err
	}

	out := make([]api.LogChunk, 0, len(chunks))
	for _, c := range chunks {
		out = append(out, api.LogChunk{FirstLine: c.FirstLine, Lines: c.Lines, Step: c.Step, StepName: c.StepName})
	}

	return out, cut, nil
}

// Lines asks the node that ran the job for its lines from first to last.
func (l *edgeJobLogs) Lines(ctx context.Context, lease string, admit func(string) bool, first, last int64,
) (api.JobLogLines, error) {
	job, err := l.admitted(ctx, lease, admit)
	if err != nil {
		return api.JobLogLines{}, err
	}

	if job.Node == "" {
		return api.JobLogLines{}, api.ErrLogNodeAway
	}

	res, err := l.plane.ReadJobLog(ctx, job.Node, nodeapi.LogReadSpec{Lease: lease,
		Ranges: []nodeapi.LogLineRange{{First: first, Last: last}}, MaxBytes: nodeapi.MaxLogReadBytes})
	if errors.Is(err, nodeplane.ErrNoNode) {
		return api.JobLogLines{}, api.ErrLogNodeAway
	}

	if err != nil {
		return api.JobLogLines{}, err
	}

	// WHAT THE NODE ANSWERED IS HELD TO WHAT WAS ASKED: lines in the range, each once and in
	// order, and no count below zero.
	out := api.JobLogLines{Held: res.Held, Cut: res.Cut, Unreadable: max(res.Unreadable, 0),
		Lines: make([]api.JobLogLine, 0, len(res.Lines))}
	after := first - 1
	for _, line := range res.Lines {
		if line.Line <= after || line.Line > last {
			continue
		}
		after = line.Line

		var at *int64
		if line.AtMillis != 0 {
			ms := line.AtMillis
			at = &ms
		}

		out.Lines = append(out.Lines, api.JobLogLine{Line: line.Line, AtMillis: at, Text: line.Text})
	}

	return out, nil
}
