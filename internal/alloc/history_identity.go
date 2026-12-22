package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// HistoryJob is what one of GitHub's scale-set messages said about the job a
// lease ran, as the history row keeps it for people to read.
type HistoryJob struct {
	// JobID is GitHub's workflow-job id, not the runner request id.
	JobID       string
	Owner       string
	Repository  string
	WorkflowRef string
	Name        string
	Event       string
	// QueuedAt, ScaleSetAssignedAt and RunnerAssignedAt are GitHub's times for
	// the job, on GitHub's clock; zero is a time the message did not carry.
	QueuedAt           time.Time
	ScaleSetAssignedAt time.Time
	RunnerAssignedAt   time.Time
	// StartedAt is GitHub's time for the job's start, from its REST record of the job; no
	// scale-set message carries it. It is written only where it can be this job's
	// (githubStart).
	StartedAt time.Time
	// FinishedAt is GitHub's time for the job's end. Only a completion gives it.
	FinishedAt time.Time
	// RunID is the workflow run of the job that started, which for a pooled
	// runner may differ from the run its lease was assigned; zero is unknown.
	// Only a JobStarted gives it.
	RunID int64
	// HeadSHA and HeadBranch are the commit and branch the job ran on, from GitHub's
	// REST record of it, which no scale-set message carries; empty is not recorded.
	HeadSHA    string
	HeadBranch string
	// RunAttempt is which attempt of its run the job was, from the same record; zero
	// is not recorded.
	RunAttempt int64
}

// Repo is the job's repository as owner/name, or whichever half is known.
func (j HistoryJob) Repo() string {
	switch {
	case j.Owner != "" && j.Repository != "":
		return j.Owner + "/" + j.Repository
	case j.Repository != "":
		return j.Repository
	default:
		return j.Owner
	}
}

// RecordJobIdentity fills in which job a lease ran on its history row, from a
// message that says what its runner ran (JobStarted) or a launch that started
// nothing, naming the job it was bought for.
//
// Each column is written once, and only while the row names no job or names
// this one, so a later message can complete the record but never rewrite it.
// A lease with no history row records nothing: the row opens at assignment,
// and a message about a lease the ledger never assigned is not evidence of a
// job this deployment ran. A write that completes the job's queue wait tells it,
// as the start does when it lands second.
func (a *Allocator) RecordJobIdentity(ctx context.Context, leaseID string, job HistoryJob) error {
	return a.recordJobIdentity(ctx, leaseID, job, false)
}

// CompleteJobIdentity is RecordJobIdentity for a completion: it fills only a row
// that already names this job, and never names one. A completion that names no
// runner finds its lease by a request id GitHub may have handed another job, and
// a restored one keeps no runner name at all, so as the first writer it could
// name a job the lease never ran and keep the job that did from ever being
// written; the row's repository is what job records are authorised by.
func (a *Allocator) CompleteJobIdentity(ctx context.Context, leaseID string, job HistoryJob) error {
	return a.recordJobIdentity(ctx, leaseID, job, true)
}

func (a *Allocator) recordJobIdentity(ctx context.Context, leaseID string, job HistoryJob, boundOnly bool) error {
	if strings.TrimSpace(leaseID) == "" || strings.TrimSpace(job.JobID) == "" {
		return nil
	}

	bound := int64(0)
	if boundOnly {
		bound = 1
	}

	return a.txTelling(ctx, func(tx *sql.Tx, told *waitsToTell) error {
		before, found, err := readJobWait(ctx, tx, leaseID)
		if err != nil || !found {
			return err
		}

		if err := state.WriteQueries(tx).RecordJobIdentity(ctx, ledgerdb.RecordJobIdentityParams{
			GithubJobID:              job.JobID,
			Repo:                     job.Repo(),
			WorkflowRef:              job.WorkflowRef,
			JobName:                  job.Name,
			Event:                    job.Event,
			GithubQueuedAt:           stamp(job.QueuedAt),
			GithubStartedAt:          stamp(githubStart(&job, &before)),
			GithubScaleSetAssignedAt: stamp(job.ScaleSetAssignedAt),
			GithubRunnerAssignedAt:   stamp(job.RunnerAssignedAt),
			GithubFinishedAt:         stamp(job.FinishedAt),
			GithubRunID:              max(job.RunID, 0),
			HeadSha:                  job.HeadSHA,
			HeadBranch:               job.HeadBranch,
			RunAttempt:               max(job.RunAttempt, 0),
			LeaseID:                  leaseID,
			BoundOnly:                bound,
		}); err != nil {
			return fmt.Errorf("alloc: record the job lease %s ran: %w", leaseID, err)
		}

		return told.ifCompleted(ctx, tx, leaseID, before)
	})
}

// githubStart is GitHub's time for the job's start where it can be this job's, and zero
// where it cannot, which leaves billet's own stamp the start.
//
// IT IS ONLY EVER A BETTER ANSWER TO A START BILLET ALREADY HAS: billet stamps a start when
// GitHub's message of it arrives, so GitHub's is no later, and one that is says the two clocks
// disagree. No job starts before it is queued, on GitHub's clock alone, or before the lease it
// ran on was bought, to the second GitHub gives it in. A record of another attempt than the
// one the row holds is another run of the job, whose start this is not.
func githubStart(job *HistoryJob, row *ledgerdb.ReadJobWaitRow) time.Time {
	started, bought := parseStamp(row.StartedAt), parseStamp(row.BoughtAt)
	queued := parseStamp(row.GithubQueuedAt)
	if queued.IsZero() {
		queued = job.QueuedAt
	}

	switch at := job.StartedAt; {
	case job.RunAttempt > 0 && row.RunAttempt > 0 && job.RunAttempt != row.RunAttempt:
		return time.Time{}
	case at.IsZero(), started.IsZero(), at.After(started):
		return time.Time{}
	case at.Before(queued.Truncate(time.Second)), at.Before(bought.Truncate(time.Second)):
		return time.Time{}
	default:
		return at
	}
}

// startOf is when a job began: GitHub's own time where the ledger holds it, and billet's
// stamp, which is when GitHub's message of the start arrived, seconds later, where it does
// not. Zero is a job that is not known to have started.
//
// FOR SAYING HOW LONG A JOB WAITED OR RAN, AND NOTHING ELSE. Whether a job ran is proved by
// billet's stamp alone.
func startOf(github, billet time.Time) time.Time {
	if billet.IsZero() || github.IsZero() {
		return billet
	}

	return github
}

// readJobWait reads the two ends of one job's wait inside a write, so the
// decision to report it is the write's own.
func readJobWait(ctx context.Context, tx *sql.Tx, leaseID string) (ledgerdb.ReadJobWaitRow, bool, error) {
	row, err := state.ReadQueries(tx).ReadJobWait(ctx, leaseID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return row, false, nil
	case err != nil:
		return row, false, fmt.Errorf("alloc: read the queue wait of lease %s: %w", leaseID, err)
	}

	return row, true, nil
}

// JobRecord is one job's history row as an operator reads it. Every empty
// string is "not recorded".
type JobRecord struct {
	LeaseID   string
	Tier      string
	Node      string
	RunID     int64
	RequestID int64
	// Job's Owner and Repository are empty: the row keeps them joined, in Repo.
	Job            HistoryJob
	Repo           string
	Conclusion     string
	FailureReason  string
	Result         string
	Disruption     string
	QueuedAt       string
	AssignedAt     string
	StartedAt      string
	FinishedAt     string
	ChosenProvider string
	InstanceType   string
	VCPU           int64
	Memory         int64
	Site           string
	// GitHubQueuedAt, GitHubScaleSetAssignedAt and GitHubRunnerAssignedAt are
	// on GitHub's clock; BoughtAt is when billet bought the lease, on its own.
	GitHubQueuedAt string
	// GitHubStartedAt is GitHub's time for the job's start, empty until it is recorded.
	GitHubStartedAt          string
	GitHubScaleSetAssignedAt string
	GitHubRunnerAssignedAt   string
	GitHubFinishedAt         string
	BoughtAt                 string
	// ResultAt is when GitHub's result reached billet, on billet's clock; empty
	// while the job has none.
	ResultAt string
	// DetailRetiredAt is when the job's destinations, egress report and guest
	// report were deleted past their retention, empty while they are kept or for
	// a job that never had them; before #519, its series with them.
	DetailRetiredAt string
	// SeriesRetiredAt is when the job's series was deleted past its own retention
	// (#519), empty while it is kept, for a job that never had one, and for one
	// whose series went with its detail before.
	SeriesRetiredAt string
	// RepositoryID and OwnerID are GitHub's ids for the job's repository and its
	// owner, read from the record of the run RepositoryRunID names (#519); zero is
	// unrecorded, and they prove the job's repository only while RepositoryRunID is
	// the run the job names now (ProvedRepository).
	RepositoryID    int64
	OwnerID         int64
	RepositoryRunID int64
	// GitHubRunID is the run of the job that started, which for a pooled runner
	// may differ from RunID; zero is not recorded.
	GitHubRunID int64
	DisruptedAt string
	// Caches is what the node observed each cache do for the job, first
	// observation kept. An empty token is not observed, and a token this binary
	// does not know is a newer binary's, kept verbatim.
	Caches CacheObservation
	// LaunchedAt, RegisteredAt, CustodyAt, TeardownAt and QuarantinedAt are when
	// the lease first entered each part of its life, on billet's clock, and
	// RunnerID is GitHub's id for the runner registered; empty or zero is not
	// recorded (never entered, or a row from before migration 65).
	LaunchedAt    string
	RegisteredAt  string
	RunnerID      int64
	CustodyAt     string
	TeardownAt    string
	QuarantinedAt string
	// LaunchIncarnation is the node process that began the launch, and
	// HolderIncarnation the one that held the compute when the lease ended.
	LaunchIncarnation string
	HolderIncarnation string
	// RerunDecision is what became of the job's chance of a re-run, RerunDecidedAt
	// when, and RerunAttempt the attempt it was decided against; empty and zero
	// until decided, and for a tier that does not ask for one.
	RerunDecision  RerunDecision
	RerunDecidedAt string
	RerunAttempt   int64
	// Predicted is what a controller refreshing hourly would have predicted the
	// job's runtime to be when it started (PredictJob). Never read from the row:
	// nil unless a reader asked, and for a job that never started.
	Predicted *RuntimeEstimate
	// NotPredicted is why a reader that asked got no prediction, when the
	// history could not be read; empty otherwise.
	NotPredicted string
}

// Runtime is how long the job held its lease, from its start to the lease's
// archive, and false while either is not recorded.
func (r JobRecord) Runtime() (time.Duration, bool) {
	return between(parseStamp(r.StartedAt), parseStamp(r.FinishedAt))
}

// Duration is how long the job ran, from GitHub starting it to GitHub's result
// reaching billet, by the rule every report counts it by (JobFact.Duration), and
// false while either is not recorded or the two are out of order. The lease's
// teardown is not in it.
func (r JobRecord) Duration() (time.Duration, bool) {
	f := JobFact{StartedAt: parseStamp(r.StartedAt), GitHubStartedAt: parseStamp(r.GitHubStartedAt),
		ResultAt: parseStamp(r.ResultAt)}

	return f.Duration()
}

// Wait is the job's queue wait by the rule every report counts it by
// (JobWait.Wait): from GitHub queueing it to its start, false when either end is
// not recorded.
func (r JobRecord) Wait() (time.Duration, bool) { return r.Waited().Wait() }

// Job reads one lease's history row. A lease that was never assigned a job is
// ErrLeaseNotFound.
func (a *Allocator) Job(ctx context.Context, leaseID string) (JobRecord, error) {
	var out JobRecord
	err := a.db.View(ctx, func(q querier) error {
		row, err := state.ReadQueries(q).ReadJob(ctx, leaseID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("alloc: %w: no job was recorded for lease %s", ErrLeaseNotFound, leaseID)
		}
		if err != nil {
			return fmt.Errorf("alloc: read the job lease %s ran: %w", leaseID, err)
		}
		out = JobRecord{
			LeaseID: row.LeaseID, Tier: row.Tier, Node: row.Node, RunID: row.RunID,
			RequestID: row.RequestID,
			Job: HistoryJob{JobID: row.GithubJobID, WorkflowRef: row.WorkflowRef,
				Name: row.JobName, Event: row.Event, HeadSHA: row.HeadSha, HeadBranch: row.HeadBranch,
				RunAttempt: row.RunAttempt},
			Repo: row.Repo, Conclusion: row.Conclusion, FailureReason: row.FailureReason,
			Result: row.Result, Disruption: row.Disruption, QueuedAt: row.QueuedAt,
			AssignedAt: row.AssignedAt, StartedAt: row.StartedAt, FinishedAt: row.FinishedAt,
			ChosenProvider: row.ChosenProvider, InstanceType: row.InstanceType,
			VCPU: row.Vcpu, Memory: row.Memory, Site: row.Site,
			GitHubQueuedAt: row.GithubQueuedAt, GitHubStartedAt: row.GithubStartedAt,
			GitHubScaleSetAssignedAt: row.GithubScaleSetAssignedAt,
			GitHubRunnerAssignedAt:   row.GithubRunnerAssignedAt, GitHubFinishedAt: row.GithubFinishedAt,
			BoughtAt:        row.BoughtAt,
			DetailRetiredAt: row.DetailRetiredAt, SeriesRetiredAt: row.SeriesRetiredAt,
			RepositoryID: row.RepositoryID, OwnerID: row.OwnerID, RepositoryRunID: row.RepositoryRunID,
			GitHubRunID: row.GithubRunID, DisruptedAt: row.DisruptedAt,
			Caches: CacheObservation{
				ImageCache: ImageCache(row.ImageCache), CacheGeneration: row.CacheGeneration,
				ActionsCache: ActionsCache(row.ActionsCache),
				BuildCaches: BuildCaches{Sticky: BuildCache(row.StickyCache), Git: BuildCache(row.GitCache),
					Bazel: BuildCache(row.BazelCache), Go: BuildCache(row.GoCache), Npm: BuildCache(row.NpmCache)},
			},
			LaunchedAt: row.LaunchedAt, RegisteredAt: row.RegisteredAt, RunnerID: row.RunnerID,
			CustodyAt: row.CustodyAt, TeardownAt: row.TeardownAt, QuarantinedAt: row.QuarantinedAt,
			LaunchIncarnation: row.LaunchIncarnation, HolderIncarnation: row.HolderIncarnation,
			RerunDecision: RerunDecision(row.RerunDecision), RerunDecidedAt: row.RerunDecidedAt,
			RerunAttempt: row.RerunAttempt, ResultAt: row.ResultAt,
		}
		return nil
	})
	return out, err
}
