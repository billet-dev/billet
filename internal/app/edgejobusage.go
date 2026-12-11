package app

import (
	"context"
	"errors"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/jobrecord"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
)

// liveUsageWait bounds how long a reader of a running job's usage waits for its node, far
// inside the command queue's own timeout: a page polling the job asks again.
const liveUsageWait = 5 * time.Second

// What a reader of a running job is told when its node cannot say what it measured so far.
// Each is could-not-tell, never a job that used nothing.
const (
	liveUsageNodeAway   = "the job is running, and the node running it could not be asked what it has measured so far"
	liveUsageNodeOld    = "the job is running on a node too old to be asked what it has measured so far; its usage comes when it ends"
	liveUsageNotMeasure = "the job is running, and its node has measured nothing of it yet"
)

// jobUsagePlane is what the API's reads of a running job's usage ask of the nodes.
type jobUsagePlane interface {
	ReadJobUsage(ctx context.Context, nodeName string, spec nodeapi.UsageReadSpec) (nodeapi.UsageReadResult, error)
}

var _ jobUsagePlane = (*nodeplane.Plane)(nil)

// liveSeries is a running job's series from the node running it (#1765), or recorded, the
// series read from the ledger, with why there is none yet: a job that is not running, or
// that no node is recorded running, keeps recorded's reason. Called only once the job's
// repository was admitted, by the read that produced recorded.
func liveSeries(ctx context.Context, a *alloc.Allocator, plane jobUsagePlane, lease string,
	recorded jobrecord.Series,
) jobrecord.Series {
	job, err := a.Job(ctx, lease)
	if err != nil || !running(job) {
		return recorded
	}

	ctx, cancel := context.WithTimeout(ctx, liveUsageWait)
	defer cancel()

	res, err := plane.ReadJobUsage(ctx, job.Node, nodeapi.UsageReadSpec{Lease: lease})
	switch {
	case errors.Is(err, nodeplane.ErrNodeTooOld):
		recorded.Unavailable = liveUsageNodeOld

		return recorded
	case err != nil:
		recorded.Unavailable = liveUsageNodeAway

		return recorded
	case !res.Measuring || len(res.Series) == 0:
		recorded.Unavailable = liveUsageNotMeasure

		return recorded
	}

	return jobrecord.LiveSeriesOf(res.Series, res.IntervalMillis, res.Unmeasured)
}

// running says a job started on a node and has neither finished nor a result: the only
// job whose node may be measuring it now.
func running(job alloc.JobRecord) bool {
	return job.Node != "" && job.StartedAt != "" && job.FinishedAt == "" && job.Result == ""
}
