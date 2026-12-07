package alloc

import (
	"errors"
	"testing"
	"time"
)

func assignedLease(t *testing.T, a *Allocator) *Lease {
	t.Helper()

	lease, err := a.Reserve(t.Context(), "small")
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if err := a.Bind(t.Context(), lease.ID, lease.Epoch, "epyc-1"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	fresh, err := a.Lease(t.Context(), lease.ID)
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	if err := a.Assign(t.Context(), fresh.ID, fresh.Epoch, 0, 77); err != nil {
		t.Fatalf("Assign: %v", err)
	}

	return fresh
}

// A LATER MESSAGE COMPLETES THE RECORD AND NEVER REWRITES IT. JobStarted may
// omit a field a completion carries, and a completion about a different job
// (a swapped pool member) must not splice its name onto the one recorded.
func TestAJobsIdentityIsWrittenOnceAndOnlyForTheSameJob(t *testing.T) {
	now := time.Now().UTC()
	a := quarantineFleet(t, &now)
	lease := assignedLease(t, a)

	started := HistoryJob{JobID: "51001", Owner: "acme", Repository: "api",
		WorkflowRef: "acme/api/.github/workflows/ci.yml@refs/heads/main", Event: "push"}
	if err := a.RecordJobIdentity(t.Context(), lease.ID, started); err != nil {
		t.Fatalf("RecordJobIdentity(started): %v", err)
	}

	other := HistoryJob{JobID: "99999", Owner: "evil", Repository: "fork",
		WorkflowRef: "evil/fork/.github/workflows/x.yml@refs/heads/x", Name: "spliced", Event: "pull_request"}
	if err := a.RecordJobIdentity(t.Context(), lease.ID, other); err != nil {
		t.Fatalf("RecordJobIdentity(other): %v", err)
	}

	completed := started
	completed.Name, completed.Event = "test (ubuntu)", "workflow_dispatch"
	if err := a.RecordJobIdentity(t.Context(), lease.ID, completed); err != nil {
		t.Fatalf("RecordJobIdentity(completed): %v", err)
	}

	got, err := a.Job(t.Context(), lease.ID)
	if err != nil {
		t.Fatalf("Job: %v", err)
	}

	want := HistoryJob{JobID: "51001", WorkflowRef: started.WorkflowRef,
		Name: "test (ubuntu)", Event: "push"}
	if got.Job != want {
		t.Errorf("job = %+v, want %+v", got.Job, want)
	}
	if got.Repo != "acme/api" {
		t.Errorf("repo = %q, want acme/api", got.Repo)
	}
	if got.RequestID != 77 || got.Tier != "small" || got.Node != "epyc-1" {
		t.Errorf("row = %+v, want request 77 on small at epyc-1", got)
	}
}

// A lease the ledger never assigned has no row to write, and reading one is
// ErrLeaseNotFound rather than an empty record.
func TestAnUnassignedLeaseRecordsNoJob(t *testing.T) {
	now := time.Now().UTC()
	a := quarantineFleet(t, &now)

	if err := a.RecordJobIdentity(t.Context(), "no-such-lease",
		HistoryJob{JobID: "1", Owner: "acme", Repository: "api"}); err != nil {
		t.Fatalf("RecordJobIdentity: %v", err)
	}
	if _, err := a.Job(t.Context(), "no-such-lease"); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("Job = %v, want ErrLeaseNotFound", err)
	}
}

func TestARepositoryIsOwnerSlashName(t *testing.T) {
	for _, tc := range []struct {
		job  HistoryJob
		want string
	}{
		{HistoryJob{Owner: "acme", Repository: "api"}, "acme/api"},
		{HistoryJob{Repository: "api"}, "api"},
		{HistoryJob{Owner: "acme"}, "acme"},
		{HistoryJob{}, ""},
	} {
		if got := tc.job.Repo(); got != tc.want {
			t.Errorf("%+v.Repo() = %q, want %q", tc.job, got, tc.want)
		}
	}
}

// A COMPLETION ONLY COMPLETES A ROW ITS JOB ALREADY NAMES: on a row naming no job it writes
// nothing, so it can never be the first to name a lease's job, and the job that ran there
// is still written; on a row naming its job it fills what that left out.
func TestACompletionOnlyCompletesARowItsJobNames(t *testing.T) {
	now := time.Now().UTC()
	a := quarantineFleet(t, &now)
	lease := assignedLease(t, a)

	read := func() JobRecord {
		t.Helper()

		got, err := a.Job(t.Context(), lease.ID)
		if err != nil {
			t.Fatalf("Job: %v", err)
		}

		return got
	}

	cancelled := HistoryJob{JobID: "job-500", Owner: "acme", Repository: "web", Event: "push"}
	if err := a.CompleteJobIdentity(t.Context(), lease.ID, cancelled); err != nil {
		t.Fatalf("CompleteJobIdentity on an unnamed row: %v", err)
	}

	if got := read(); got.Job.JobID != "" || got.Repo != "" {
		t.Fatalf("a completion named an unnamed row %q in %q", got.Job.JobID, got.Repo)
	}

	ran := HistoryJob{JobID: "job-501", Owner: "acme", Repository: "api", Event: "push"}
	if err := a.RecordJobIdentity(t.Context(), lease.ID, ran); err != nil {
		t.Fatalf("RecordJobIdentity: %v", err)
	}

	if err := a.CompleteJobIdentity(t.Context(), lease.ID, HistoryJob{JobID: "job-501", Name: "test"}); err != nil {
		t.Fatalf("CompleteJobIdentity on its own row: %v", err)
	}

	if got := read(); got.Job.JobID != "job-501" || got.Repo != "acme/api" || got.Job.Name != "test" {
		t.Fatalf("the row says %+v in %q, want job-501 in acme/api named test", got.Job, got.Repo)
	}
}
