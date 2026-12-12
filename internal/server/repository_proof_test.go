package server

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
)

// runRecordReader is a provisioner whose target answers GitHub's record of a run, and keeps every
// run it was asked for.
type runRecordReader struct {
	*fakeProvisioner

	mu   sync.Mutex
	runs []int64
	// repository is the repository its records name, err what it answers instead.
	repository string
	err        error
}

func (r *runRecordReader) WorkflowRun(_ context.Context, owner, repository string, runID int64) (WorkflowRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.runs = append(r.runs, runID)
	if r.err != nil {
		return WorkflowRun{}, r.err
	}
	if owner+"/"+repository != "acme/api" {
		return WorkflowRun{}, errors.New("asked under the wrong repository")
	}

	return WorkflowRun{ID: runID, Repository: r.repository, RepositoryID: 1428, OwnerID: 3456}, nil
}

func (r *runRecordReader) DefaultBranch(context.Context, string, string) (string, error) {
	return "main", nil
}

func (r *runRecordReader) asked() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]int64(nil), r.runs...)
}

// startedInRun600 is a pool whose two runners started jobs of acme/api's run 600.
func startedInRun600(t *testing.T) (*runnerlessPool, alloc.PoolRunner, alloc.PoolRunner) {
	t.Helper()

	return startedInRuns(t, 600, 600)
}

// startedInRuns is a pool whose two runners started jobs of acme/api's runs a and b.
func startedInRuns(t *testing.T, a, b int64) (*runnerlessPool, alloc.PoolRunner, alloc.PoolRunner) {
	t.Helper()

	p := newRunnerlessPool(t, job11, job12)
	runnerA := p.launchedFor11(t)
	runnerB, err := p.a.PoolRunnerLaunchedFor(t.Context(), p.l.tier, 12)
	if err != nil {
		t.Fatalf("the runner launched for 12: %v", err)
	}
	started := func(job dispatch.Job, runner alloc.PoolRunner, id int64) dispatch.Job {
		job.RunID = a
		if id == 78 {
			job.RunID = b
		}
		job.RunnerID, job.RunnerName = id, runner.RunnerName
		job.Owner, job.Repository = "acme", "api"
		return job
	}
	if err := p.l.handle(t.Context(), &Message{MessageID: 2, Statistics: &Statistics{TotalAssignedJobs: 2},
		Started: []dispatch.Job{started(job12, runnerA, 77), started(job13, runnerB, 78)}}); err != nil {
		t.Fatalf("start jobs 12 and 13: %v", err)
	}

	return p, runnerA, runnerB
}

// A JOB'S REPOSITORY IS PROVED BY GITHUB'S IDS FROM ITS RUN'S RECORD (#519): one read of a run proves
// every job of it, a pass with nothing to prove asks nothing, a record naming another repository
// proves nothing and is asked again only after a backoff.
func TestAJobsRepositoryIsProvedFromItsRunsRecord(t *testing.T) {
	t.Parallel()

	p, runnerA, runnerB := startedInRun600(t)
	reader := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "Acme/API"}
	s := New(p.a, reader, []config.Tier{tier(p.l.tier)}, "test", nil)
	targets := map[string]Target{p.l.tier: {Config: config.GitHubTarget{Name: "acme"}, Provisioner: reader}}
	sweep := newRepositoryProofSweep()
	now := time.Now()

	s.proveRepositoriesOnce(t.Context(), targets, sweep, now)
	if got := reader.asked(); len(got) != 1 || got[0] != 600 {
		t.Fatalf("the first pass read runs %v; want run 600 once for both jobs", got)
	}
	for _, lease := range []string{runnerA.LeaseID, runnerB.LeaseID} {
		rec, err := p.a.Job(t.Context(), lease)
		if err != nil {
			t.Fatal(err)
		}
		if repo, owner, ok := rec.ProvedRepository(); !ok || repo != 1428 || owner != 3456 {
			t.Errorf("job %s proved %d, %d, %v; want GitHub's ids from the run's record", lease, repo, owner, ok)
		}
	}
	s.proveRepositoriesOnce(t.Context(), targets, sweep, now.Add(repositoryProofEvery))
	if got := reader.asked(); len(got) != 1 {
		t.Errorf("a pass with every job proved read runs %v again", got[1:])
	}
}

// A RECORD OF ANOTHER REPOSITORY, A READ THAT FAILS, AND A THROTTLE PROVE NOTHING (#519): the run is
// backed off, never asked on every pass, and a throttle pauses the installation.
func TestARunsProofThatFailsBacksOffOrPauses(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		repository string
		err        error
	}{
		"another repository": {repository: "acme/web"},
		"refused":            {repository: "acme/api", err: ErrRunRecordRefused},
		"throttled":          {repository: "acme/api", err: ErrRunRecordThrottled},
	} {
		p, runnerA, _ := startedInRun600(t)
		reader := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: tc.repository, err: tc.err}
		s := New(p.a, reader, []config.Tier{tier(p.l.tier)}, "test", nil)
		targets := map[string]Target{p.l.tier: {Config: config.GitHubTarget{Name: "acme"}, Provisioner: reader}}
		sweep := newRepositoryProofSweep()
		now := time.Now()

		s.proveRepositoriesOnce(t.Context(), targets, sweep, now)
		rec, err := p.a.Job(t.Context(), runnerA.LeaseID)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, ok := rec.ProvedRepository(); ok {
			t.Errorf("%s: the job is proved", name)
		}
		s.proveRepositoriesOnce(t.Context(), targets, sweep, now.Add(repositoryProofEvery))
		if got := reader.asked(); len(got) != 1 {
			t.Errorf("%s: read runs %v within the backoff; want one read", name, got)
		}
		_, paused := sweep.paused["target acme"]
		if paused != errors.Is(tc.err, ErrRunRecordThrottled) {
			t.Errorf("%s: the installation paused %v; want a pause for a throttle alone", name, paused)
		}
	}
}

// A PASS READS ONE RUN AN INSTALLATION (#519), under the reserve the scale-set client and the cache
// authority keep, and the next pass reads the next.
func TestAPassReadsOneRunAnInstallation(t *testing.T) {
	t.Parallel()

	p, _, _ := startedInRuns(t, 600, 601)
	reader := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api"}
	s := New(p.a, reader, []config.Tier{tier(p.l.tier)}, "test", nil)
	targets := map[string]Target{p.l.tier: {Config: config.GitHubTarget{Name: "acme"}, Provisioner: reader}}
	sweep := newRepositoryProofSweep()
	now := time.Now()

	s.proveRepositoriesOnce(t.Context(), targets, sweep, now)
	if got := reader.asked(); len(got) != 1 {
		t.Fatalf("one pass read runs %v; want one", got)
	}
	s.proveRepositoriesOnce(t.Context(), targets, sweep, now.Add(repositoryProofEvery))
	if got := reader.asked(); len(got) != 2 || got[0] == got[1] {
		t.Errorf("two passes read runs %v; want each run once", got)
	}
}

// budgetedRunRecordReader is a runRecordReader whose installation states a budget.
type budgetedRunRecordReader struct {
	*runRecordReader

	remaining, limit int64
	reset            time.Time
}

func (r *budgetedRunRecordReader) RESTHeadroom() (int64, int64, time.Time, bool) {
	return r.remaining, r.limit, r.reset, true
}

// AN INSTALLATION DOWN TO ITS RESERVE IS NOT READ (#519), as the queue times leave it: the scale-set
// client, the runner-group checks and the cache authority draw on the same budget.
func TestAnInstallationDownToItsReserveProvesNothing(t *testing.T) {
	t.Parallel()

	p, _, _ := startedInRun600(t)
	now := time.Now()
	reader := &budgetedRunRecordReader{runRecordReader: &runRecordReader{fakeProvisioner: &fakeProvisioner{},
		repository: "acme/api"}, remaining: 100, limit: 5000, reset: now.Add(30 * time.Minute)}
	s := New(p.a, reader, []config.Tier{tier(p.l.tier)}, "test", nil)
	targets := map[string]Target{p.l.tier: {Config: config.GitHubTarget{Name: "acme"}, Provisioner: reader}}
	sweep := newRepositoryProofSweep()

	s.proveRepositoriesOnce(t.Context(), targets, sweep, now)
	if got := reader.asked(); len(got) != 0 {
		t.Errorf("an installation down to its reserve was read for runs %v", got)
	}
	// ITS HOUR OVER, it is read again.
	s.proveRepositoriesOnce(t.Context(), targets, sweep, now.Add(time.Hour))
	if got := reader.asked(); len(got) != 1 {
		t.Errorf("after the hour, runs read %v; want one", got)
	}
}
