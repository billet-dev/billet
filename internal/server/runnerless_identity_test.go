package server

import (
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
)

// A RUNNERLESS COMPLETION NEVER NAMES THE LEASE ITS REQUEST ID FINDS: the job ended with no
// runner, and GitHub may hand the runner launched for its request another job, so the
// lease's history row must name the job that runner ran, whose repository is what job
// records and logs are authorised by. Recorded from the cancellation, the cancelled job's
// repository would win the write-once identity and the job that ran could never be named,
// so readers of one repository would be shown another's job. Driven through handle on a
// direct lease; a pool runner launched for a cancelled job is
// TestARunnerlessCancellationLeavesTheIdleRunnerLaunchedForItToThePool's.
func TestARunnerlessCompletionNeverNamesTheLeaseAnotherJobRuns(t *testing.T) {
	t.Parallel()

	tiers := []config.Tier{tier("billet-4vcpu-a")}
	a := newAllocator(t, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, tiers)
	l := NewListener(a, tiers[0].Label, &fakeSession{},
		WithCompletionStore(openState(t)), WithRunner(&fakeRunner{}))

	// THE LEASE LAUNCHED FOR JOB 31, of acme/web, whose job is cancelled before any runner
	// takes it: GitHub reports that with no runner, naming request 31.
	lease := holdRunning(t, l, a, tiers[0].Label, 31)

	canceled := dispatch.Job{RequestID: 31, RunID: 310, JobID: "job-31", Owner: "acme", Repository: "web",
		WorkflowRef: "acme/web/.github/workflows/ci.yml@refs/heads/main", Result: "Canceled"}
	if err := l.handle(t.Context(), &Message{MessageID: 1, Completed: []dispatch.Job{canceled}}); err != nil {
		t.Fatalf("the runnerless cancellation was refused: %v", err)
	}

	if got, err := a.Job(t.Context(), lease.ID); err != nil {
		t.Fatalf("Job after the cancellation: %v", err)
	} else if got.Job.JobID != "" || got.Repo != "" {
		t.Errorf("after a runnerless cancellation the lease's row names %q in %q, a job it never ran",
			got.Job.JobID, got.Repo)
	}

	// AND THE JOB ITS RUNNER RAN, of acme/api, is the one its row names.
	started := dispatch.Job{RequestID: 32, RunID: 320, JobID: "job-32", Owner: "acme", Repository: "api",
		WorkflowRef: "acme/api/.github/workflows/ci.yml@refs/heads/main", Event: "push",
		RunnerID: 77, RunnerName: provider.InstanceName(lease.ID)}
	if err := l.handle(t.Context(), &Message{MessageID: 2, Started: []dispatch.Job{started}}); err != nil {
		t.Fatalf("start job 32 on the runner launched for 31: %v", err)
	}

	got, err := a.Job(t.Context(), lease.ID)
	if err != nil {
		t.Fatalf("Job after the start: %v", err)
	}

	if got.Job.JobID != "job-32" || got.Repo != "acme/api" {
		t.Errorf("the lease that ran job 32 names %q in %q, want job-32 in acme/api", got.Job.JobID, got.Repo)
	}
}

// AND NOR DOES ONE RESTORED AFTER A CRASH: a restored completion keeps no runner name, so
// only the times a completion that named its runner persists say it did; one with none
// completes what its job's start bound and never names the lease (the restore of one that
// did is TestARestoredCompletionRecordsTheResultItsCrashLost).
func TestARestoredRunnerlessCompletionNeverNamesTheLease(t *testing.T) {
	t.Parallel()

	tiers := []config.Tier{tier("billet-4vcpu-a")}
	a := newAllocator(t, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, tiers)
	db := openState(t)

	original := NewListener(a, tiers[0].Label, &fakeSession{}, WithCompletionStore(db), WithRunner(&fakeRunner{}))
	lease := holdRunning(t, original, a, tiers[0].Label, 41)

	if _, err := db.PutPendingCompletion(t.Context(), state.PendingCompletion{
		Tier: tiers[0].Label, RequestID: 41, RunID: 410, Result: "Canceled",
		LeaseID: lease.ID, LeaseEpoch: lease.Epoch, Outcome: string(alloc.PhaseDone), MessageID: 7,
		JobID: "job-41", JobOwner: "acme", JobRepository: "web",
		JobWorkflowRef: "acme/web/.github/workflows/ci.yml@refs/heads/main",
	}); err != nil {
		t.Fatalf("PutPendingCompletion: %v", err)
	}

	restarted := NewListener(a, tiers[0].Label, &fakeSession{}, WithCompletionStore(db), WithRunner(&fakeRunner{}))
	if err := restarted.restoreCompletions(t.Context()); err != nil {
		t.Fatalf("restoreCompletions: %v", err)
	}

	if got, err := a.Job(t.Context(), lease.ID); err != nil {
		t.Fatalf("Job after the restore: %v", err)
	} else if got.Job.JobID != "" || got.Repo != "" {
		t.Errorf("a restored runnerless completion named the lease %q in %q, a job it never ran", got.Job.JobID,
			got.Repo)
	}

	started := dispatch.Job{RequestID: 42, RunID: 420, JobID: "job-42", Owner: "acme", Repository: "api",
		RunnerID: 78, RunnerName: provider.InstanceName(lease.ID)}
	if err := restarted.handle(t.Context(), &Message{MessageID: 2, Started: []dispatch.Job{started}}); err != nil {
		t.Fatalf("start job 42 on the runner launched for 41: %v", err)
	}

	if got, err := a.Job(t.Context(), lease.ID); err != nil {
		t.Fatalf("Job after the start: %v", err)
	} else if got.Job.JobID != "job-42" || got.Repo != "acme/api" {
		t.Errorf("the lease that ran job 42 names %q in %q, want job-42 in acme/api", got.Job.JobID, got.Repo)
	}
}
