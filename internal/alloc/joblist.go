package alloc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// MaxJobListPage bounds one read of ListJobs.
const MaxJobListPage = 1000

// JobFilter narrows a list of jobs to a window of when billet was assigned
// them, [Since, Until), both required, and a tier, empty for every tier. A
// repository or a workflow is GitHub's name, compared without case, and the
// caller compares those row by row (joblist.sql says why).
type JobFilter struct {
	Tier  string
	Since time.Time
	Until time.Time
}

// JobCursor is where a list continues: the assignment time and lease of the last
// job the page before held, both or neither. The zero cursor is the newest job.
type JobCursor struct {
	QueuedAt string
	LeaseID  string
}

// Zero says the cursor is the start of the list.
func (c JobCursor) Zero() bool { return c.QueuedAt == "" }

// JobSummary is one job as a list shows it. Every empty string and zero is "not
// recorded"; QueuedAt and the other times are the ledger's stamps, verbatim.
type JobSummary struct {
	LeaseID string
	Tier    string
	// GitHubTarget is the GitHub path of the owner whose runner the lease held, recorded as the
	// lease closed (migration 72); empty while it runs, and where no list reads it.
	GitHubTarget string
	Node         string
	Repo         string
	// Admission is what a reader is admitted to the job by: its repository's ids
	// proved for its run, and Repo (#519).
	Admission   JobRepository
	WorkflowRef string
	JobName     string
	// GitHubRunID is the run of the job that started, zero while none is known;
	// never the run the lease was assigned, which for a pooled lease can be
	// another repository's.
	GitHubRunID int64
	RunAttempt  int64
	// HeadSHA and HeadBranch are the commit and branch GitHub records the run at,
	// empty until they are recorded.
	HeadSHA    string
	HeadBranch string
	Result     string
	Conclusion string
	Disruption string
	QueuedAt   string
	AssignedAt string
	StartedAt  string
	FinishedAt string
	ResultAt   string
	// GitHubQueuedAt is when GitHub queued the job, on GitHub's clock; empty until
	// it is recorded.
	GitHubQueuedAt string
	// GitHubStartedAt is when GitHub says the job began, on GitHub's clock; empty until it
	// is recorded.
	GitHubStartedAt string
	VCPU            int64
	Memory          int64
	// InstanceType is the shape a bought lease ran on, empty for a host's.
	InstanceType string
	Caches       CacheObservation
	// Usage is the host's report, nil when none was recorded. It carries the
	// groups, the window, CPU, peak memory and energy with its source; nothing
	// else is read.
	Usage *JobUsage
}

// Wait is the job's queue wait by the rule every report counts it by (JobWait.Wait):
// from GitHub queueing it to its start, false when either end is not recorded.
// GitHub's clock and billet's meet here, so a wait can be a little below zero.
func (s *JobSummary) Wait() (time.Duration, bool) {
	return JobWait{QueuedAt: parseStamp(s.GitHubQueuedAt), StartedAt: parseStamp(s.StartedAt),
		GitHubStartedAt: parseStamp(s.GitHubStartedAt)}.Wait()
}

// Duration is how long the job ran by the rule every report counts it by
// (JobFact.Duration): from its start to GitHub's result reaching billet, false when
// either end is missing or the two are out of order.
func (s *JobSummary) Duration() (time.Duration, bool) {
	f := JobFact{StartedAt: parseStamp(s.StartedAt), GitHubStartedAt: parseStamp(s.GitHubStartedAt),
		ResultAt: parseStamp(s.ResultAt)}

	return f.Duration()
}

// Began is when the job began by the rule Wait and Duration count from, and zero where
// billet has not recorded that it did.
func (s *JobSummary) Began() time.Time {
	return startOf(parseStamp(s.GitHubStartedAt), parseStamp(s.StartedAt))
}

// Cursor is the cursor that continues a list after this job.
func (s *JobSummary) Cursor() JobCursor { return JobCursor{QueuedAt: s.QueuedAt, LeaseID: s.LeaseID} }

// ListJobs reads one page of the jobs billet was assigned in the filter's
// window, newest first, after the cursor, at most limit of them. Fewer than
// limit means the list is exhausted. The filter is the person's narrowing and
// never their authorisation, which the caller decides row by row.
func (a *Allocator) ListJobs(ctx context.Context, f JobFilter, after JobCursor, limit int) ([]JobSummary, error) {
	switch {
	case limit <= 0 || limit > MaxJobListPage:
		return nil, fmt.Errorf("alloc: a page of jobs holds 1 to %d, not %d", MaxJobListPage, limit)
	case f.Since.IsZero() || f.Until.IsZero():
		return nil, errors.New("alloc: a list of jobs needs both ends of its window")
	case !f.Until.After(f.Since):
		return nil, errors.New("alloc: a list of jobs needs a window that ends after it begins")
	case (after.QueuedAt == "") != (after.LeaseID == ""):
		return nil, errors.New("alloc: a cursor names both the time and the lease it continues after, or neither")
	}

	// THE LEDGER'S OWN STAMP, OR NOTHING: a cursor comes back from a caller, and a
	// time in another format compares as a string to somewhere else in the list.
	upto := ts(f.Until)
	if !after.Zero() {
		at, err := time.Parse(timestampFormat, after.QueuedAt)
		if err != nil || ts(at) != after.QueuedAt {
			return nil, errors.New("alloc: a cursor's time is not one the ledger wrote")
		}
		upto = after.QueuedAt
	}

	var out []JobSummary

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListJobSummaries(ctx, ledgerdb.ListJobSummariesParams{
			Since: ts(f.Since), Until: ts(f.Until), Upto: upto, AfterQueuedAt: after.QueuedAt,
			AfterLease: after.LeaseID, Tier: f.Tier, MaxRows: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list the jobs of a window: %w", err)
		}

		out = make([]JobSummary, 0, len(rows))
		for i := range rows {
			out = append(out, jobSummaryOf(&rows[i]))
		}

		return nil
	})

	return out, err
}

// ListRunJobs reads at most limit of the jobs that started in one of GitHub's
// workflow runs, which GitHub numbers once across every repository, every
// attempt's, oldest assignment first (ListRunJobSummaries). The caller admits
// each by its repository's proved ids and judges what it may show.
func (a *Allocator) ListRunJobs(ctx context.Context, runID int64, limit int) ([]JobSummary, error) {
	if runID <= 0 {
		return nil, fmt.Errorf("alloc: run %d is not one GitHub numbers", runID)
	}
	if limit <= 0 {
		return nil, fmt.Errorf("alloc: a read of a run's jobs holds at least one, not %d", limit)
	}

	var out []JobSummary

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListRunJobSummaries(ctx, ledgerdb.ListRunJobSummariesParams{
			RunID: runID, MaxRows: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list the jobs of run %d: %w", runID, err)
		}

		out = make([]JobSummary, 0, len(rows))
		for i := range rows {
			row := ledgerdb.ListJobSummariesRow(rows[i])
			out = append(out, jobSummaryOf(&row))
		}

		return nil
	})

	return out, err
}

func jobSummaryOf(r *ledgerdb.ListJobSummariesRow) JobSummary {
	s := JobSummary{
		LeaseID: r.LeaseID, Tier: r.Tier, Node: r.Node, Repo: r.Repo,
		Admission: repositoryAdmission(r.Repo, r.ProvedRepositoryID, r.ProvedOwnerID), WorkflowRef: r.WorkflowRef,
		JobName: r.JobName, GitHubRunID: r.GithubRunID, RunAttempt: r.RunAttempt, HeadSHA: r.HeadSha,
		HeadBranch: r.HeadBranch, Result: r.Result,
		Conclusion: r.Conclusion, Disruption: r.Disruption, QueuedAt: r.QueuedAt, AssignedAt: r.AssignedAt,
		StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, ResultAt: r.ResultAt, GitHubQueuedAt: r.GithubQueuedAt,
		GitHubStartedAt: r.GithubStartedAt,
		VCPU:            r.Vcpu, Memory: r.Memory, InstanceType: r.InstanceType,
		Caches: CacheObservation{
			ImageCache: ImageCache(r.ImageCache), ActionsCache: ActionsCache(r.ActionsCache),
			BuildCaches: BuildCaches{Sticky: BuildCache(r.StickyCache), Git: BuildCache(r.GitCache),
				Bazel: BuildCache(r.BazelCache), Go: BuildCache(r.GoCache), Npm: BuildCache(r.NpmCache)},
		},
	}
	if r.HasUsage == 0 {
		return s
	}

	var unmeasured []string
	if r.Unmeasured != "" {
		unmeasured = strings.Split(r.Unmeasured, ",")
	}
	s.Usage = &JobUsage{Unmeasured: unmeasured, WindowMillis: r.WindowMs, CPUUserMicros: r.CpuUserUs,
		CPUSystemMicros: r.CpuSystemUs, MemoryPeakBytes: r.MemoryPeakBytes,
		EnergyActiveMicrojoules: r.EnergyActiveUj, EnergyIdleMicrojoules: r.EnergyIdleUj, EnergySource: r.EnergySource}

	return s
}
