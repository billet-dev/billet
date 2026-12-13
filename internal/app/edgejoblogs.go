package app

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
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

// maxLogChunks is the most of a job's chunks one read of the index answers.
const maxLogChunks = 20_000

// A search's own bounds across jobs: the rows of its leases' jobs it matches, and how long it
// reads the index.
const (
	logSearchMaxScan = 1_000_000
	logSearchBudget  = 12 * time.Second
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
	// searchBudget is how long a search reads the index, logSearchBudget where zero.
	searchBudget time.Duration
}

// admitted is the job of lease, read afresh, once admit says its repository may be seen. A
// job whose repository was never recorded is nobody's.
func (l *edgeJobLogs) admitted(ctx context.Context, lease string, admit func(alloc.JobRepository) bool) (alloc.JobRecord, error) {
	job, err := l.jobs.Job(ctx, lease)
	if err != nil {
		return alloc.JobRecord{}, err
	}

	if job.Repo == "" || !admit(job.Repository()) {
		return alloc.JobRecord{}, jobrecord.ErrNotAdmitted
	}

	return job, nil
}

// Admit reads the job's row and admits it.
func (l *edgeJobLogs) Admit(ctx context.Context, lease string, admit func(alloc.JobRepository) bool) error {
	_, err := l.admitted(ctx, lease, admit)

	return err
}

// Chunks is the job's chunks from the index, from the day it was assigned, since a chunk
// reaches the index no earlier than its job runs, to the last day the index holds: a node
// ships again everything it holds to an index it has not reached (a promoted or restored
// controller's), on whatever day that is, and its own retention and the index's bound how
// many days are read. A time the ledger wrote that cannot be read bounds nothing.
func (l *edgeJobLogs) Chunks(ctx context.Context, lease string, admit func(alloc.JobRepository) bool) ([]api.LogChunk, bool, error) {
	job, err := l.admitted(ctx, lease, admit)
	if err != nil {
		return nil, false, err
	}

	since, err := time.Parse(time.RFC3339Nano, job.QueuedAt)
	if err != nil {
		since = time.Time{}
	}

	chunks, cut, err := state.ReadLogIndexLease(ctx, l.dir, lease, since, time.Time{}, maxLogChunks)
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
func (l *edgeJobLogs) Lines(ctx context.Context, lease string, admit func(alloc.JobRepository) bool, first, last int64,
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

// CheckQuery says whether the index can search a person's query, by the parser and the match
// a search reads it with.
func (l *edgeJobLogs) CheckQuery(query string) error {
	_, err := logMatch(query)

	return err
}

// logMatch is a person's query as the index's match, or ErrLogQuery in the API's words.
func logMatch(query string) (string, error) {
	must, mustNot, err := state.ParseLogQuery(query)
	if err != nil {
		return "", logQueryRefused(err)
	}

	match, err := state.BuildLogMatch(must, mustNot)
	if err != nil {
		return "", logQueryRefused(err)
	}

	return match, nil
}

// LinesAt asks the node that ran the job for the numbered lines alone, in one read: the read's
// byte bound is then spent on them, never on the lines between them.
func (l *edgeJobLogs) LinesAt(ctx context.Context, lease string, admit func(alloc.JobRepository) bool, lines []int64,
) (api.JobLogLines, error) {
	job, err := l.admitted(ctx, lease, admit)
	if err != nil {
		return api.JobLogLines{}, err
	}

	if job.Node == "" {
		return api.JobLogLines{}, api.ErrLogNodeAway
	}

	ranges := make([]nodeapi.LogLineRange, 0, len(lines))
	asked := make(map[int64]bool, len(lines))
	for _, n := range lines {
		ranges = append(ranges, nodeapi.LogLineRange{First: n, Last: n})
		asked[n] = true
	}

	res, err := l.plane.ReadJobLog(ctx, job.Node, nodeapi.LogReadSpec{Lease: lease, Ranges: ranges,
		MaxBytes: nodeapi.MaxLogReadBytes})
	if errors.Is(err, nodeplane.ErrNoNode) {
		return api.JobLogLines{}, api.ErrLogNodeAway
	}

	if err != nil {
		return api.JobLogLines{}, err
	}

	// WHAT THE NODE ANSWERED IS HELD TO WHAT WAS ASKED: lines asked for, each once and in order.
	out := api.JobLogLines{Held: res.Held, Cut: res.Cut, Unreadable: max(res.Unreadable, 0),
		Lines: make([]api.JobLogLine, 0, len(res.Lines))}
	after := int64(-1)
	for _, line := range res.Lines {
		if !asked[line.Line] || line.Line <= after {
			continue
		}
		after = line.Line
		out.Lines = append(out.Lines, api.JobLogLine{Line: line.Line, Text: line.Text})
	}

	return out, nil
}

// Search searches the index for spec's query in spec's leases' rows alone (ADR-031), newest
// first, counting each line once however many days hold it. ITS OWN BUDGET IS A CUT, its
// caller's end is its caller's, and anything else the index met is could-not-tell; so is a
// window older than the first day the index holds, which a retention or a new index leaves.
func (l *edgeJobLogs) Search(ctx context.Context, spec api.LogSearchSpec) (api.LogSearchFound, error) {
	match, err := logMatch(spec.Query)
	if err != nil {
		return api.LogSearchFound{}, err
	}

	var level *joblog.Level
	if spec.Level != "" {
		lv, ok := joblog.ParseLevel(spec.Level)
		if !ok {
			return api.LogSearchFound{}, fmt.Errorf("%w: level %q", api.ErrLogQuery, spec.Level)
		}
		level = &lv
	}

	budget := l.searchBudget
	if budget <= 0 {
		budget = logSearchBudget
	}

	bounded, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	found := api.LogSearchFound{Counts: make([]int, spec.Buckets())}
	seen := map[string]bool{}

	cut, err := state.SearchLogIndex(bounded, l.dir, state.LogSearch{Match: match, Since: spec.Since,
		MaxScan: logSearchMaxScan, Leases: spec.Leases, Visit: func(h state.LogHit) bool {
			// A LINE THE INDEX HELD FOR ANOTHER JOB is never one: the leases are the caller's.
			if !spec.Leases[h.Lease] || h.ReceivedAt.Before(spec.Since) || (level != nil && h.Level != *level) {
				return true
			}

			// A LINE IS IN TWO FILES WHEN A NODE RE-SHIPPED IT ON A LATER DAY.
			key := h.Lease + "/" + strconv.FormatInt(h.Line, 10)
			if seen[key] {
				return true
			}
			seen[key] = true

			found.Matches++
			spec.Count(found.Counts, h.ReceivedAt)
			if len(found.Hits) < spec.MaxHits {
				found.Hits = append(found.Hits, api.FoundLine{Lease: h.Lease, Line: h.Line, Level: h.Level.String(),
					Step: h.Step, StepName: h.StepName, ReceivedAt: h.ReceivedAt})
			}

			return found.Matches < spec.MaxMatches
		}})

	switch {
	case ctx.Err() != nil:
		return api.LogSearchFound{}, ctx.Err()
	case bounded.Err() != nil:
		found.Cut = true
	case errors.Is(err, state.ErrLogIndexAbsent):
		return api.LogSearchFound{}, api.ErrLogIndexAbsent
	case err != nil:
		return api.LogSearchFound{}, err
	default:
		found.Cut = cut
	}

	from, held, err := state.LogIndexFrom(l.dir)
	switch {
	case errors.Is(err, state.ErrLogIndexAbsent):
		return api.LogSearchFound{}, api.ErrLogIndexAbsent
	case err != nil:
		return api.LogSearchFound{}, err
	case !held || from.After(spec.Since.UTC().Truncate(24*time.Hour)):
		found.Cut = true
	}

	return found, nil
}

// logQueryRefused is the index's refusal of a query in the API's words, with its own why.
func logQueryRefused(err error) error {
	if !errors.Is(err, state.ErrLogQuery) {
		return err
	}

	return fmt.Errorf("%w: %s", api.ErrLogQuery, strings.TrimPrefix(err.Error(), state.ErrLogQuery.Error()+": "))
}
