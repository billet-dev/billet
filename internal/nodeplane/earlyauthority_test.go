package nodeplane_test

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/server"
)

// earlyJIT is a target whose GitHub records a pull request's run of acme/api, with
// lease l1's runner running a job of it.
type earlyJIT struct {
	*targetJIT
	reads atomic.Int64
	// fork makes every run it records a fork's pull request.
	fork bool
	// left is what its installation says remains of 5,000 requests; zero is not stated.
	left atomic.Int64
}

func (e *earlyJIT) RESTHeadroom() (int64, int64, time.Time, bool) {
	return e.left.Load(), 5000, time.Now().Add(time.Hour), e.left.Load() > 0
}

func (e *earlyJIT) RunnerStates(_ context.Context, _, _ string, runID int64,
) (map[string]server.RunJobState, error) {
	e.reads.Add(1)
	if runID != 31 {
		return map[string]server.RunJobState{"billet-someone-else": {JobID: 4, Status: "in_progress"}}, nil
	}

	return map[string]server.RunJobState{"billet-l1": {JobID: 9, Status: "in_progress"}}, nil
}

func (e *earlyJIT) WorkflowRun(_ context.Context, _, _ string, runID int64) (server.WorkflowRun, error) {
	head := "acme/api"
	if e.fork {
		head = "someone/api"
	}

	return server.WorkflowRun{ID: runID, Event: "pull_request", HeadBranch: "feature",
		Repository: "acme/api", HeadRepository: head,
		PullRequests: []server.RunPullRequest{{Number: 7, Base: "release"}}}, nil
}

func (e *earlyJIT) DefaultBranch(context.Context, string, string) (string, error) { return "main", nil }

// A LEASE NOT YET BOUND IS ANSWERED FOR READS FROM THE RUN ITS NODE NAMES, and only
// from that: a question naming no run is answered unbound as before, a lease answers
// for the first run it named and no other, and once JobStarted has bound the job the
// run named is not read at all. The lease starts as every minted runner does, with
// its row recorded and no job on it. So under ref-scoped (#1720), which is default-branch
// and more.
func TestAnUnboundLeaseIsAnsweredForReadsFromTheRunItNames(t *testing.T) {
	t.Parallel()

	for _, publish := range []config.CachePublish{config.CachePublishDefaultBranch, config.CachePublishRefScoped} {
		t.Run(string(publish), func(t *testing.T) {
			t.Parallel()

			answeredForReadsFromTheRunItNames(t, publish)
		})
	}
}

// answeredForReadsFromTheRunItNames is TestAnUnboundLeaseIsAnsweredForReadsFromTheRunItNames
// for a tier publishing under publish.
func answeredForReadsFromTheRunItNames(t *testing.T, publish config.CachePublish) {
	t.Helper()

	store := &fakeStore{lease: &alloc.Lease{
		ID: "l1", Tier: "billet-2vcpu", Node: "n1", Epoch: 1, RequestID: 7,
	}}
	log := slog.New(slog.DiscardHandler)
	p := nodeplane.New(log, deployment, time.Minute, nodeplane.WithTierCatalog([]config.Tier{{
		Label: "billet-2vcpu", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux,
		VCPU: 2, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64",
		Cache:      &config.TierCache{Publish: publish},
		CacheScope: &config.CacheScope{Owner: "acme", Repository: "api"},
	}}))
	jit := &earlyJIT{targetJIT: &targetJIT{}}
	srv := httptest.NewServer(nodeplane.Handler(log, p, store, jit))
	t.Cleanup(srv.Close)
	c := dial(t, srv.URL)
	if err := store.RegisterPoolRunner(t.Context(), alloc.PoolRunner{
		RunnerName: "billet-l1", LeaseID: "l1", Tier: "billet-2vcpu",
	}); err != nil {
		t.Fatalf("record the minted runner: %v", err)
	}

	if a, err := c.CacheAuthority(t.Context(), "l1"); err != nil || a.JobID != "" || a.Proven ||
		jit.reads.Load() != 0 {
		t.Fatalf("naming no run = %+v, err %v, after %d reads; want unbound and nothing read",
			a, err, jit.reads.Load())
	}

	// A BUDGET DOWN TO ITS RESERVE READS NOTHING, and spends none of the lease's reads.
	jit.left.Store(999)
	if a, err := c.CacheAuthorityFor(t.Context(), "l1", 31); err != nil || a.Proven || jit.reads.Load() != 0 {
		t.Fatalf("in the reserve = %+v, err %v, after %d reads; want unbound and nothing read", a, err, jit.reads.Load())
	}
	jit.left.Store(1000)

	a, err := c.CacheAuthorityFor(t.Context(), "l1", 31)
	if err != nil || !a.Proven || !a.Provisional || a.WriteOwnRef || a.PublishDefault ||
		a.JobID != "github-job-9" || a.Ref != "refs/pull/7/merge" || a.BaseRef != "refs/heads/release" {
		t.Fatalf("naming its run = %+v, err %v; want the run's refs, proven, provisional, no write", a, err)
	}

	reads := jit.reads.Load()
	// WHAT IS PROVED STANDS while the budget is in its reserve.
	jit.left.Store(999)
	if kept, err := c.CacheAuthorityFor(t.Context(), "l1", 31); err != nil || !kept.Proven || jit.reads.Load() != reads {
		t.Fatalf("a proved answer in the reserve = %+v, err %v, after %d more reads; want it kept",
			kept, err, jit.reads.Load()-reads)
	}
	jit.left.Store(1000)
	if other, err := c.CacheAuthorityFor(t.Context(), "l1", 32); err != nil || other.JobID != "" ||
		other.Proven || other.NoPullRequest || jit.reads.Load() != reads {
		t.Fatalf("naming another run = %+v, err %v, after %d more reads; want unbound and nothing read",
			other, err, jit.reads.Load()-reads)
	}

	// JOBSTARTED BINDS THE JOB onto the row the mint wrote.
	store.mu.Lock()
	row := store.pool["billet-l1"]
	row.RunID, row.JobID = 31, "job-7"
	store.pool["billet-l1"] = row
	store.mu.Unlock()
	reads = jit.reads.Load()
	bound, err := c.CacheAuthorityFor(t.Context(), "l1", 31)
	if err != nil || bound.JobID != "job-7" || bound.Provisional || jit.reads.Load() != reads {
		t.Fatalf("once bound = %+v, err %v, after %d more reads; want job-7, not provisional, and the "+
			"named run not read", bound, err, jit.reads.Load()-reads)
	}
}

// A RUN THAT IS DEFINITELY NO PULL REQUEST IS SAID TO BE, AND KEPT (#1720): a fork's pull
// request, its job found in progress on this lease's runner, is answered unproven and
// NoPullRequest across the wire, and a later ask is answered so without reading again.
func TestAForksRunIsAnsweredNoPullRequestAndKept(t *testing.T) {
	t.Parallel()

	store := &fakeStore{lease: &alloc.Lease{
		ID: "l1", Tier: "billet-2vcpu", Node: "n1", Epoch: 1, RequestID: 7,
	}}
	log := slog.New(slog.DiscardHandler)
	p := nodeplane.New(log, deployment, time.Minute, nodeplane.WithTierCatalog([]config.Tier{{
		Label: "billet-2vcpu", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux,
		VCPU: 2, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64",
		Cache:      &config.TierCache{Publish: config.CachePublishRefScoped},
		CacheScope: &config.CacheScope{Owner: "acme", Repository: "api"},
	}}))
	jit := &earlyJIT{targetJIT: &targetJIT{}, fork: true}
	srv := httptest.NewServer(nodeplane.Handler(log, p, store, jit))
	t.Cleanup(srv.Close)
	c := dial(t, srv.URL)
	if err := store.RegisterPoolRunner(t.Context(), alloc.PoolRunner{
		RunnerName: "billet-l1", LeaseID: "l1", Tier: "billet-2vcpu",
	}); err != nil {
		t.Fatalf("record the minted runner: %v", err)
	}

	a, err := c.CacheAuthorityFor(t.Context(), "l1", 31)
	if err != nil || a.Proven || a.JobID != "" || !a.NoPullRequest {
		t.Fatalf("a fork's run = %+v, err %v; want unbound and no pull request", a, err)
	}

	reads := jit.reads.Load()
	if again, err := c.CacheAuthorityFor(t.Context(), "l1", 31); err != nil || !again.NoPullRequest ||
		jit.reads.Load() != reads {
		t.Fatalf("asked again = %+v, err %v, after %d more reads; want it kept", again, err,
			jit.reads.Load()-reads)
	}
}
