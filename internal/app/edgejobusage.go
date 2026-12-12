package app

import (
	"context"
	"errors"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// liveUsageWait bounds how long a reader of a running job's usage waits for its node, far
// inside the command queue's own timeout: a page polling the job asks again.
const liveUsageWait = 5 * time.Second

// What a reader of a running job is told when its node cannot say what it measured so far.
// Each is could-not-tell, never a job that used nothing.
const (
	liveUsageNodeAway   = "the job is running, and the node running it could not be asked what it has measured so far"
	liveUsageNodeOld    = "the job is running on a node too old to be asked what it has measured so far; its usage comes when it ends"
	liveUsageNotMeasure = "the job is running, and its node holds no samples of it now"
	liveUsageMalformed  = "the job is running, and its node's answer about its usage could not be read"
)

// jobUsagePlane is what the API's reads of a running job's usage ask of the nodes.
type jobUsagePlane interface {
	ReadJobUsage(ctx context.Context, nodeName string, spec nodeapi.UsageReadSpec) (nodeapi.UsageReadResult, error)
}

var _ jobUsagePlane = (*nodeplane.Plane)(nil)

// liveSeries is a running job's series from the node running it (#1765), or recorded, the
// series read from the ledger, with why there is none yet: a job that is not running, or
// that no node is recorded running, keeps recorded's reason. Called only once the job's
// repository was admitted, by the read that produced recorded. A job's row that cannot be
// read is an error, could-not-tell, never a job with no report.
func liveSeries(ctx context.Context, a *alloc.Allocator, plane jobUsagePlane, lease string,
	recorded jobrecord.Series,
) (jobrecord.Series, error) {
	job, err := a.Job(ctx, lease)
	if err != nil {
		return jobrecord.Series{}, err
	}
	if !running(job) {
		return recorded, nil
	}

	ctx, cancel := context.WithTimeout(ctx, liveUsageWait)
	defer cancel()

	res, err := plane.ReadJobUsage(ctx, job.Node, nodeapi.UsageReadSpec{Lease: lease})
	switch {
	case errors.Is(err, nodeplane.ErrNodeTooOld):
		recorded.Unavailable = liveUsageNodeOld
	case err != nil:
		recorded.Unavailable = liveUsageNodeAway
	case !res.Measuring && len(res.Series) == 0:
		recorded.Unavailable = liveUsageNotMeasure
	case !wellFormed(res):
		recorded.Unavailable = liveUsageMalformed
	default:
		live := jobrecord.LiveSeriesOf(res.Series, res.IntervalMillis, res.Unmeasured)
		// WHAT THE ROW THE NODE WAS CHOSEN BY IS ADMITTED BY, never the earlier read's.
		live.Admission = job.Repository()
		// THE SAMPLER'S OWN COUNT, so a series the node thinned to fit its bound never reads as
		// fewer samples than the read before it.
		if live.Live {
			live.Samples = max(live.Samples, int(res.Samples))
		}

		return live, nil
	}

	return recorded, nil
}

// maxLiveUnmeasured bounds the groups a node may name as unmeasured, past every group a usage
// report has.
const maxLiveUnmeasured = 16

// wellFormed says a node's answer is one a node at VersionLiveUsage sends: measuring, a series
// within its bound, a positive interval and a count no smaller than nothing, and a bounded list
// of unmeasured groups. Anything else is said as an answer that could not be read.
func wellFormed(res nodeapi.UsageReadResult) bool {
	return res.Measuring && len(res.Series) > 0 && len(res.Series) <= nodeapi.MaxUsageReadBytes &&
		res.IntervalMillis > 0 && res.Samples >= 0 && len(res.Unmeasured) <= maxLiveUnmeasured
}

// running says a job started on a node and has neither finished nor a result: the only
// job whose node may be measuring it now.
func running(job alloc.JobRecord) bool {
	return job.Node != "" && job.StartedAt != "" && job.FinishedAt == "" && job.Result == ""
}
