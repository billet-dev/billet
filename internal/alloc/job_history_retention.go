package alloc

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

const (
	// UsageConfirmedFor is how long a usage export's last confirmation lets the
	// retention delete: past it nothing goes and `billet check` says so, since a
	// consumer that went quiet may have stopped. Longer than a month, so a monthly
	// export is never late.
	UsageConfirmedFor = 35 * 24 * time.Hour

	// codeBuildSweptPast is how long after a CodeBuild job finished a clean sweep of
	// every path must have run before its lease may go. The sweep removes a
	// registration only hours after its lease closed, by the ledger's clock and by
	// AWS's; a month is past both whatever either clock did.
	codeBuildSweptPast = 30 * 24 * time.Hour

	// identitiesPerJob bounds how many scheduler ids a batch deletes for each of its
	// jobs: a job takes at most two, one of each kind, and what a batch leaves is above
	// every later batch's ids too, so a later one takes it.
	identitiesPerJob = 4
)

// JobHistoryHold is why the retention may delete nothing at all. The empty value is
// that it may.
type JobHistoryHold string

const (
	// HoldUsageUnconfirmed is usage exported and never confirmed, and HoldUsageStale
	// one confirmed longer ago than UsageConfirmedFor.
	HoldUsageUnconfirmed JobHistoryHold = "usage-unconfirmed"
	HoldUsageStale       JobHistoryHold = "usage-confirmation-stale"
)

// JobHistoryLimits is what may be deleted now, read once a pass. What it says stays
// true while it is used: a confirmation, a sweep and an age only ever let more go, and
// each batch asks the rest again in its own transaction.
type JobHistoryLimits struct {
	Hold JobHistoryHold
	// Before is the cutoff a job finished before; UsageBefore the usage number it is
	// below; CodeBuildBefore the cutoff of a CodeBuild job, zero to keep every one.
	Before          time.Time
	UsageBefore     int64
	CodeBuildBefore time.Time
	// Confirmed is the export's last confirmation, where usage is exported.
	Confirmed state.UsageConfirmed
}

// JobHistoryPreview is what a retention would delete, and what it would keep though it
// is old enough.
type JobHistoryPreview struct {
	Limits JobHistoryLimits
	// Jobs may go, finished between Oldest and Newest.
	Jobs           int64
	Oldest, Newest time.Time
	// Aged is every job old enough, and Unconfirmed those of them whose usage is not
	// confirmed as stored.
	Aged, Unconfirmed int64
}

// TrimmedJobs is what one batch deleted.
type TrimmedJobs struct {
	Jobs, Identities int
	Oldest, Newest   time.Time
}

// JobHistoryLimits reads what policy lets go at now. A policy without a retention is an
// error, never a cutoff of now.
func (a *Allocator) JobHistoryLimits(ctx context.Context, policy config.JobHistoryPolicy) (JobHistoryLimits, error) {
	if policy.Retention < config.MinJobHistoryRetention {
		return JobHistoryLimits{}, fmt.Errorf("alloc: a job history retention of %s is under %s",
			policy.Retention, config.MinJobHistoryRetention)
	}
	now := a.now()
	out := JobHistoryLimits{Before: now.Add(-policy.Retention), UsageBefore: math.MaxInt64}

	err := a.db.View(ctx, func(q querier) error {
		if policy.Exported {
			confirmed, err := state.ReadUsageConfirmed(ctx, q)
			if err != nil {
				return err
			}
			out.Confirmed, out.UsageBefore = confirmed, confirmed.Sequence
			switch {
			case confirmed.Sequence == 0:
				out.Hold = HoldUsageUnconfirmed
			case now.Sub(confirmed.ConfirmedAt) > UsageConfirmedFor:
				out.Hold = HoldUsageStale
			}
		}

		var err error
		out.CodeBuildBefore, err = codeBuildSweptBefore(ctx, state.ReadQueries(q))

		return err
	})

	return out, err
}

// codeBuildSweptBefore is the moment up to which every CodeBuild job's staged
// registration was dealt with, zero where that is not proved: the sweep never removes a
// registration whose lease the ledger does not know, so deleting the lease first would
// leave a runner's credential behind for good.
//
// PROVED BY A CLEAN PASS OVER EVERY PATH, the oldest of them deciding. A host that never
// named its path is never swept, and a pass that stopped says nothing about the rest.
func codeBuildSweptBefore(ctx context.Context, q state.ReadOps) (time.Time, error) {
	paths, err := q.ListCodeBuildRegistrationPaths(ctx, string(config.ProviderCodeBuild))
	if err != nil {
		return time.Time{}, fmt.Errorf("alloc: list codebuild registration paths: %w", err)
	}
	sweeps, err := q.ListCredentialSweeps(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("alloc: list credential sweeps: %w", err)
	}
	type key struct{ region, path string }
	swept := map[key]time.Time{}
	for _, s := range sweeps {
		at, err := time.Parse(time.RFC3339Nano, s.SweptAt)
		if err != nil || s.Error != "" {
			continue
		}
		swept[key{s.Region, s.Path}] = at
	}

	var oldest time.Time
	for _, p := range paths {
		at := swept[key{p.CodebuildRegion, p.CodebuildJitPath}]
		if p.CodebuildRegion == "" || p.CodebuildJitPath == "" || at.IsZero() {
			return time.Time{}, nil
		}
		if oldest.IsZero() || at.Before(oldest) {
			oldest = at
		}
	}
	if oldest.IsZero() {
		return time.Time{}, nil
	}

	return oldest.Add(-codeBuildSweptPast), nil
}

// codeBuildCutoff is the CodeBuild cutoff as the queries compare it: a zero one is
// before every time, so it keeps every CodeBuild job.
func (l JobHistoryLimits) codeBuildCutoff() string {
	if l.CodeBuildBefore.IsZero() {
		return ""
	}

	return ts(l.CodeBuildBefore)
}

// PreviewJobHistory says what l would delete, and deletes nothing.
func (a *Allocator) PreviewJobHistory(ctx context.Context, l JobHistoryLimits) (JobHistoryPreview, error) {
	out := JobHistoryPreview{Limits: l}

	err := a.db.View(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)
		aged, err := q.CountAgedJobs(ctx, ledgerdb.CountAgedJobsParams{
			UsageBefore: l.UsageBefore, Before: ts(l.Before),
		})
		if err != nil {
			return fmt.Errorf("alloc: count jobs past their retention: %w", err)
		}
		out.Aged, out.Unconfirmed = aged.Jobs, aged.Unconfirmed
		if l.Hold != "" {
			return nil
		}
		row, err := q.CountTrimmableJobs(ctx, ledgerdb.CountTrimmableJobsParams{
			Before: ts(l.Before), UsageBefore: l.UsageBefore, CodebuildBefore: l.codeBuildCutoff(),
		})
		if err != nil {
			return fmt.Errorf("alloc: count jobs the retention may delete: %w", err)
		}
		out.Jobs = row.Jobs
		if row.Jobs == 0 {
			return nil
		}
		if out.Oldest, err = time.Parse(time.RFC3339Nano, row.Oldest); err != nil {
			return fmt.Errorf("alloc: when the oldest job finished: %w", err)
		}
		if out.Newest, err = time.Parse(time.RFC3339Nano, row.Newest); err != nil {
			return fmt.Errorf("alloc: when the newest job finished: %w", err)
		}

		return nil
	})

	return out, err
}

// TrimmableJobs lists at most limit jobs l lets go, the oldest first. It is a read:
// finding them stays outside the writer's transaction.
func (a *Allocator) TrimmableJobs(ctx context.Context, l JobHistoryLimits, limit int) ([]string, error) {
	if l.Hold != "" {
		return nil, nil
	}
	var out []string

	err := a.db.View(ctx, func(q querier) error {
		var err error
		out, err = state.ReadQueries(q).ListTrimmableJobs(ctx, ledgerdb.ListTrimmableJobsParams{
			Before: ts(l.Before), UsageBefore: l.UsageBefore, CodebuildBefore: l.codeBuildCutoff(),
			MaxRows: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list jobs the retention may delete: %w", err)
		}

		return nil
	})

	return out, err
}

// TrimJobs deletes the whole record of those of leaseIDs that l still lets go, in one
// transaction, with the scheduler ids made before the newest of theirs.
func (a *Allocator) TrimJobs(ctx context.Context, l JobHistoryLimits, leaseIDs []string) (TrimmedJobs, error) {
	if l.Hold != "" || len(leaseIDs) == 0 {
		return TrimmedJobs{}, nil
	}
	listed, err := packLeaseIDs(leaseIDs)
	if err != nil {
		return TrimmedJobs{}, err
	}

	var out TrimmedJobs
	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		out = TrimmedJobs{}
		// READ IN THE TRANSACTION THAT DELETES: a lease the list named may since have
		// gained a completion or an alert.
		rows, err := state.ReadQueries(tx).ReadTrimmableBatch(ctx, ledgerdb.ReadTrimmableBatchParams{
			Before: ts(l.Before), UsageBefore: l.UsageBefore, CodebuildBefore: l.codeBuildCutoff(), Packed: listed,
		})
		if err != nil {
			return fmt.Errorf("alloc: read the jobs the retention may delete: %w", err)
		}
		if len(rows) == 0 {
			return nil
		}

		ids := make([]string, 0, len(rows))
		var lowest, usageThrough int64
		var finishedThrough string
		for i := range rows {
			r := &rows[i]
			finished, err := time.Parse(time.RFC3339Nano, r.FinishedAt)
			if err != nil {
				return fmt.Errorf("alloc: when job %s finished: %w", r.LeaseID, err)
			}
			ids = append(ids, r.LeaseID)
			lowest, usageThrough = min(lowest, r.RequestID), max(usageThrough, r.UsageSeq)
			if out.Oldest.IsZero() || finished.Before(out.Oldest) {
				out.Oldest = finished
			}
			if finished.After(out.Newest) {
				out.Newest, finishedThrough = finished, r.FinishedAt
			}
		}
		packed, err := packLeaseIDs(ids)
		if err != nil {
			return err
		}

		q := state.WriteQueries(tx)
		if err := trimJobRows(ctx, q, packed, len(ids)); err != nil {
			return err
		}
		out.Jobs = len(ids)

		// ONLY billet's OWN IDS ARE AN AGE, and they are negative: a job GitHub gave a
		// request id of its own says nothing about when any of billet's was made.
		if lowest < 0 {
			most := int64(len(ids) * identitiesPerJob)
			jobs, err := q.TrimJobIdentities(ctx, ledgerdb.TrimJobIdentitiesParams{FromID: lowest, MaxRows: most})
			if err != nil {
				return fmt.Errorf("alloc: delete old jobs' scheduler ids: %w", err)
			}
			slots, err := q.TrimPoolSlotIdentities(ctx,
				ledgerdb.TrimPoolSlotIdentitiesParams{FromID: lowest, MaxRows: most})
			if err != nil {
				return fmt.Errorf("alloc: delete old pool slots' scheduler ids: %w", err)
			}
			out.Identities = int(jobs + slots)
		}

		if err := q.RecordJobHistoryTrim(ctx, ledgerdb.RecordJobHistoryTrimParams{
			Jobs: int64(len(ids)), At: ts(a.now()), FinishedThrough: finishedThrough, UsageThrough: usageThrough,
		}); err != nil {
			return fmt.Errorf("alloc: record what the job history's retention deleted: %w", err)
		}

		return nil
	})
	if err != nil {
		return TrimmedJobs{}, err
	}

	return out, nil
}

// trimJobRows deletes every row packed's jobs own. A history row or a lease that was
// not there to delete is an error that takes the batch back: each was read in this
// transaction.
func trimJobRows(ctx context.Context, q state.WriteOps, packed string, jobs int) error {
	for _, table := range []struct {
		name string
		trim func(context.Context, string) error
	}{
		{"usage", q.TrimJobUsage}, {"series", q.TrimJobSeries}, {"run windows", q.TrimJobRunWindows},
		{"destinations", q.TrimJobDestinations}, {"destination openings", q.TrimJobDestinationOpenings},
		{"guest reports", q.TrimJobGuestReports}, {"guest memory", q.TrimJobGuestMemory},
		{"egress", q.TrimJobEgress}, {"test results", q.TrimJobTestResults},
	} {
		if err := table.trim(ctx, packed); err != nil {
			return fmt.Errorf("alloc: delete old jobs' %s: %w", table.name, err)
		}
	}
	for _, table := range []struct {
		name string
		trim func(context.Context, string) (int64, error)
	}{{"history", q.TrimJobHistory}, {"leases", q.TrimLeases}} {
		n, err := table.trim(ctx, packed)
		if err != nil {
			return fmt.Errorf("alloc: delete old jobs' %s: %w", table.name, err)
		}
		if n != int64(jobs) {
			return fmt.Errorf("alloc: deleting %d old jobs' %s took %d rows, so nothing was deleted", jobs, table.name, n)
		}
	}

	return nil
}

// TrimRunRecords deletes what is kept by workflow run rather than by job, for runs
// settled or read before l's cutoff: recoveries, re-runs and pull requests.
func (a *Allocator) TrimRunRecords(ctx context.Context, l JobHistoryLimits) error {
	if l.Hold != "" {
		return nil
	}

	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		before := ts(l.Before)
		for _, trim := range []func(context.Context, string) error{
			q.TrimStrandedRecoveries, q.TrimJobReruns, q.TrimRunPullRequests, q.TrimRunPullRequestReads,
		} {
			if err := trim(ctx, before); err != nil {
				return fmt.Errorf("alloc: delete old runs' records: %w", err)
			}
		}

		return nil
	})
}
