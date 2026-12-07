package app

import (
	"context"
	"errors"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/jobrecord"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/state"
)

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

// Chunks is the job's chunks from the index, from the day it was assigned: a chunk reaches
// the index no earlier than its job runs. A time the ledger wrote that cannot be read reads
// every day the index holds.
func (l *edgeJobLogs) Chunks(ctx context.Context, lease string, admit func(string) bool) ([]api.LogChunk, bool, error) {
	job, err := l.admitted(ctx, lease, admit)
	if err != nil {
		return nil, false, err
	}

	since, err := time.Parse(time.RFC3339Nano, job.QueuedAt)
	if err != nil {
		since = time.Time{}
	}

	chunks, cut, err := state.ReadLogIndexLease(ctx, l.dir, lease, since)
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

	out := api.JobLogLines{Held: res.Held, Cut: res.Cut, Unreadable: res.Unreadable,
		Lines: make([]api.JobLogLine, 0, len(res.Lines))}
	for _, line := range res.Lines {
		if line.Line < first || line.Line > last {
			continue
		}

		var at *int64
		if line.AtMillis != 0 {
			ms := line.AtMillis
			at = &ms
		}

		out.Lines = append(out.Lines, api.JobLogLine{Line: line.Line, AtMillis: at, Text: line.Text})
	}

	return out, nil
}
