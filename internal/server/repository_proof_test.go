package server

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// runRecordReader is a provisioner whose target answers GitHub's record of a run, and keeps every
// run it was asked for.
type runRecordReader struct {
	*fakeProvisioner

	mu   sync.Mutex
	runs []int64
	// repository is the repository its records name, err what it answers instead, and
	// failRuns the runs whose reads fail.
	repository string
	err        error
	failRuns   []int64
	// pulls is what each record lists of its run's pull requests.
	pulls alloc.RunPullRequests
}

func (r *runRecordReader) RunIdentity(_ context.Context, owner, repository string, runID int64) (RunIdentity, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.runs = append(r.runs, runID)
	if r.err != nil {
		return RunIdentity{}, r.err
	}
	if slices.Contains(r.failRuns, runID) {
		return RunIdentity{}, errors.New("connection reset")
	}
	if owner+"/"+repository != "acme/api" {
		return RunIdentity{}, errors.New("asked under the wrong repository")
	}

	return RunIdentity{ID: runID, Repository: r.repository, RepositoryID: 1428, OwnerID: 3456, PullRequests: r.pulls}, nil
}

func (r *runRecordReader) asked() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]int64(nil), r.runs...)
}

// startedInRun600 is a pool whose two runners started jobs of acme/api's run 600.
func startedInRun600(t *testing.T) (*runnerlessPool, alloc.PoolRunner, alloc.PoolRunner) {
	t.Helper()

	return startedInRuns(t, 600)
}

// startedInRuns is a pool whose two runners started jobs of acme/api's runs 600 and b, the
// second assigned after the first.
func startedInRuns(t *testing.T, b int64) (*runnerlessPool, alloc.PoolRunner, alloc.PoolRunner) {
	t.Helper()

	p := newRunnerlessPool(t, job11, job12)
	runnerA := p.launchedFor11(t)
	runnerB, err := p.a.PoolRunnerLaunchedFor(t.Context(), p.l.tier, 12)
	if err != nil {
		t.Fatalf("the runner launched for 12: %v", err)
	}
	started := func(job dispatch.Job, runner alloc.PoolRunner, id int64) dispatch.Job {
		job.RunID = 600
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

// THE SWEEP RECORDS A RUN'S PULL REQUESTS WITH ITS PROOF (#519), from the same read: its jobs are then their
// pull request's own, by the ids the read proved.
func TestTheSweepRecordsARunsPullRequestsWithItsProof(t *testing.T) {
	t.Parallel()

	p, runnerA, runnerB := startedInRun600(t)
	reader := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api",
		pulls: alloc.RunPullRequests{Read: true, List: []alloc.RunPullRequest{{Number: 7, BaseRepositoryID: 1428}}}}
	s := New(p.a, reader, []config.Tier{tier(p.l.tier)}, "test", nil)
	targets := map[string]Target{p.l.tier: {Config: config.GitHubTarget{Name: "acme"}, Provisioner: reader}}

	s.proveRepositoriesOnce(t.Context(), targets, newRepositoryProofSweep(), time.Now())
	if got := reader.asked(); len(got) != 1 {
		t.Fatalf("the pass read runs %v; want run 600 once", got)
	}

	since := time.Now().Add(-time.Hour)
	prs, err := p.a.PullRequestsDue(t.Context(), since, time.Now(), 10)
	if err != nil || len(prs) != 1 || prs[0] != (alloc.PullRequestRef{RepositoryID: 1428, Number: 7}) {
		t.Fatalf("pull requests = %+v, %v; want acme/api's 7", prs, err)
	}
	jobs, err := p.a.PullRequestJobs(t.Context(), prs[0], since)
	got := map[string]bool{}
	for _, j := range jobs {
		got[j.LeaseID] = true
	}
	if err != nil || len(got) != 2 || !got[runnerA.LeaseID] || !got[runnerB.LeaseID] {
		t.Errorf("7's jobs = %v, %v; want both jobs of run 600", got, err)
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
		"credential refused": {repository: "acme/api", err: errors.Join(ErrRunRecordRefused, ErrRunRecordCredentialRefused)},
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
		wantPause := errors.Is(tc.err, ErrRunRecordThrottled) || errors.Is(tc.err, ErrRunRecordCredentialRefused)
		if paused != wantPause {
			t.Errorf("%s: the installation paused %v; want %v: a throttle or a refused credential pauses it", name,
				paused, wantPause)
		}
	}
}

// A PASS READS ONE RUN AN INSTALLATION (#519), under the reserve the scale-set client and the cache
// authority keep, and the next pass reads the next.
func TestAPassReadsOneRunAnInstallation(t *testing.T) {
	t.Parallel()

	p, _, _ := startedInRuns(t, 601)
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

// THE BACKLOG IS NEVER STARVED BY NEW RUNS (#519): a run of the backlog's page no slot reached is read on
// a later pass rather than paged past, and every fourth pass reads the backlog first.
func TestTheBacklogIsNeverStarvedByNewRuns(t *testing.T) {
	t.Parallel()

	p, _, _ := startedInRuns(t, 601)
	reader := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api"}
	s := New(p.a, reader, []config.Tier{tier(p.l.tier)}, "test", nil)
	targets := map[string]Target{p.l.tier: {Config: config.GitHubTarget{Name: "acme"}, Provisioner: reader}}
	sweep := newRepositoryProofSweep()
	// ONE JOB A PAGE, so the newest page is run 601's job and the backlog's run 600's.
	sweep.pageRows = 1
	// THE NEXT PASS IS THE FOURTH, which reads the backlog first.
	sweep.passes = repositoryProofBacklogFirst - 1

	s.proveRepositoriesOnce(t.Context(), targets, sweep, time.Now())
	if got := reader.asked(); len(got) != 1 || got[0] != 600 {
		t.Fatalf("the fourth pass read runs %v; want the backlog's run 600 first", got)
	}

	q, _, _ := startedInRuns(t, 601)
	other := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api"}
	s = New(q.a, other, []config.Tier{tier(q.l.tier)}, "test", nil)
	targets = map[string]Target{q.l.tier: {Config: config.GitHubTarget{Name: "acme"}, Provisioner: other}}
	sweep = newRepositoryProofSweep()
	sweep.pageRows = 1
	s.proveRepositoriesOnce(t.Context(), targets, sweep, time.Now())
	if got := other.asked(); len(got) != 1 || got[0] != 601 {
		t.Fatalf("the first pass read runs %v; want the newest run 601", got)
	}
	// THE BACKLOG'S RUN NO SLOT REACHED is where the backlog resumes, and the next pass reads it.
	s.proveRepositoriesOnce(t.Context(), targets, sweep, time.Now().Add(repositoryProofEvery))
	if got := other.asked(); len(got) != 2 || got[1] != 600 {
		t.Errorf("the second pass read runs %v; want the backlog's run 600 it passed over", got)
	}
}

// THE BACKLOG RESUMES AT ITS RUN NO SLOT REACHED (#519), never past it: the newest run's read fails and
// is backed off, so the next pass's slot goes to the backlog's run the first pass passed over.
func TestTheBacklogResumesAtItsRunNoSlotReached(t *testing.T) {
	t.Parallel()

	p, _, _ := startedInRuns(t, 601)
	reader := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api", failRuns: []int64{601}}
	s := New(p.a, reader, []config.Tier{tier(p.l.tier)}, "test", nil)
	targets := map[string]Target{p.l.tier: {Config: config.GitHubTarget{Name: "acme"}, Provisioner: reader}}
	sweep := newRepositoryProofSweep()
	sweep.pageRows = 1
	now := time.Now()

	s.proveRepositoriesOnce(t.Context(), targets, sweep, now)
	s.proveRepositoriesOnce(t.Context(), targets, sweep, now.Add(repositoryProofEvery))
	if got := reader.asked(); len(got) != 2 || got[0] != 601 || got[1] != 600 {
		t.Errorf("two passes read runs %v; want the newest 601, then the backlog's 600 the first passed over", got)
	}
}

// startedInThreeRuns is a pool whose three runners started jobs of acme/api's runs 611, 612 and 613,
// assigned in that order.
func startedInThreeRuns(t *testing.T) *runnerlessPool {
	t.Helper()

	return startedInRunsOf(t, 611, 612, 613)
}

// startedInRunsOf is a pool whose three runners started jobs of acme/api's runs, assigned in the order
// named.
func startedInRunsOf(t *testing.T, runs ...int64) *runnerlessPool {
	t.Helper()

	p := newRunnerlessPool(t, job11, job12, job13)
	var started []dispatch.Job
	for i, request := range []int64{11, 12, 13} {
		runner, err := p.a.PoolRunnerLaunchedFor(t.Context(), p.l.tier, request)
		if err != nil {
			t.Fatalf("the runner launched for %d: %v", request, err)
		}
		started = append(started, dispatch.Job{RequestID: request, RunID: runs[i], JobID: runner.LeaseID,
			RunnerID: int64(40 + i), RunnerName: runner.RunnerName, Owner: "acme", Repository: "api"})
	}
	if err := p.l.handle(t.Context(), &Message{MessageID: 2, Started: started,
		Statistics: &Statistics{TotalAssignedJobs: len(started)}}); err != nil {
		t.Fatalf("start three jobs: %v", err)
	}

	return p
}

// THE BACKLOG RESUMES INSIDE ITSELF (#519): with a page a job and the two newest runs' reads failing and
// backed off, the backlog's first run is read and the next pass resumes below it, at the third run; a
// backlog started over would find only runs backed off.
func TestTheBacklogResumesInsideItself(t *testing.T) {
	t.Parallel()

	p := startedInThreeRuns(t)
	reader := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api", failRuns: []int64{613, 612}}
	s := New(p.a, reader, []config.Tier{tier(p.l.tier)}, "test", nil)
	targets := map[string]Target{p.l.tier: {Config: config.GitHubTarget{Name: "acme"}, Provisioner: reader}}
	sweep := newRepositoryProofSweep()
	sweep.pageRows = 1
	now := time.Now()

	// PASS ONE: 613, the newest, fails; the backlog's 612 waits for the slot it spent.
	s.proveRepositoriesOnce(t.Context(), targets, sweep, now)
	// PASS TWO: 613 is backed off, so the backlog's 612 is read, fails, and the backlog moves below it.
	s.proveRepositoriesOnce(t.Context(), targets, sweep, now.Add(repositoryProofEvery))
	// PASS THREE: the newest page is still 613, backed off; the backlog resumes at 611, below 612.
	s.proveRepositoriesOnce(t.Context(), targets, sweep, now.Add(2*repositoryProofEvery))
	if got := reader.asked(); len(got) != 3 || got[0] != 613 || got[1] != 612 || got[2] != 611 {
		t.Errorf("three passes read runs %v; want 613, then the backlog's 612, then 611 below it", got)
	}
}

// EVERY FOURTH PASS READS THE NEWEST PAGE FROM ITS OLDEST (#519): with both runs on the one page and no
// backlog, a stream of newer runs never keeps the slot from the older.
func TestTheFourthPassReadsTheNewestPageFromItsOldest(t *testing.T) {
	t.Parallel()

	p, _, _ := startedInRuns(t, 601)
	reader := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api"}
	s := New(p.a, reader, []config.Tier{tier(p.l.tier)}, "test", nil)
	targets := map[string]Target{p.l.tier: {Config: config.GitHubTarget{Name: "acme"}, Provisioner: reader}}
	sweep := newRepositoryProofSweep()
	sweep.passes = repositoryProofBacklogFirst - 1

	s.proveRepositoriesOnce(t.Context(), targets, sweep, time.Now())
	if got := reader.asked(); len(got) != 1 || got[0] != 600 {
		t.Errorf("the fourth pass read runs %v; want the older run 600 first", got)
	}
}

// A RUN READ FROM THE NEWEST PAGE HOLDS NO PLACE ON THE BACKLOG'S (#519): its run on the backlog's page
// too is the run already read, so the backlog moves past it, and the next pass reads the run below.
func TestARunReadOnTheNewestPageHoldsNoPlaceOnTheBacklog(t *testing.T) {
	t.Parallel()

	p := startedInThreeRuns(t)
	reader := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api", failRuns: []int64{612}}
	s := New(p.a, reader, []config.Tier{tier(p.l.tier)}, "test", nil)
	targets := map[string]Target{p.l.tier: {Config: config.GitHubTarget{Name: "acme"}, Provisioner: reader}}
	sweep := newRepositoryProofSweep()
	sweep.pageRows = 1
	now := time.Now()

	// PASS ONE proves 613; the backlog's 612 waits for the slot it spent.
	s.proveRepositoriesOnce(t.Context(), targets, sweep, now)
	// PASS TWO: 612 is the newest page now and the backlog's; read once, it fails and is backed off.
	s.proveRepositoriesOnce(t.Context(), targets, sweep, now.Add(repositoryProofEvery))
	// PASS THREE: the backlog has moved past 612, so it reads 611.
	s.proveRepositoriesOnce(t.Context(), targets, sweep, now.Add(2*repositoryProofEvery))
	if got := reader.asked(); len(got) != 3 || got[0] != 613 || got[1] != 612 || got[2] != 611 {
		t.Errorf("three passes read runs %v; want 613, 612, then 611 below it", got)
	}
}

// A PAUSED INSTALLATION HOLDS NO OTHER'S BACKLOG (#519): installation a, throttled, has runs on the
// backlog's pages above installation b's, and b's run is read while a waits out its pause.
func TestAPausedInstallationHoldsNoOthersBacklog(t *testing.T) {
	t.Parallel()

	tiers := []config.Tier{tier("billet-4vcpu-a"), tier("billet-4vcpu-b")}
	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, tiers)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	now := time.Now()
	at := func(ago time.Duration) string {
		return now.Add(-ago).UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
	}
	// NEWEST FIRST: a's 703 and 702, then b's 801.
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, row := range []struct {
			lease, tier string
			run         int64
			ago         time.Duration
		}{
			{"a-703", "billet-4vcpu-a", 703, time.Minute},
			{"a-702", "billet-4vcpu-a", 702, 2 * time.Minute},
			{"b-801", "billet-4vcpu-b", 801, 3 * time.Minute},
		} {
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO job_history
				(lease_id, tier, queued_at, started_at, repo, github_run_id) VALUES ($1, $2, $3, $3, 'acme/api', $4)`,
				row.lease, row.tier, at(row.ago), row.run); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	throttled := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api",
		err: ErrRunRecordThrottled}
	reader := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api"}
	s := New(a, reader, tiers, "test", nil)
	targets := map[string]Target{
		"billet-4vcpu-a": {Config: config.GitHubTarget{Name: "acme"}, Provisioner: throttled},
		"billet-4vcpu-b": {Config: config.GitHubTarget{Name: "beta"}, Provisioner: reader},
	}
	sweep := newRepositoryProofSweep()
	sweep.pageRows = 1

	for pass := range 4 {
		s.proveRepositoriesOnce(t.Context(), targets, sweep, now.Add(time.Duration(pass)*repositoryProofEvery))
	}
	if got := throttled.asked(); len(got) != 1 {
		t.Errorf("the throttled installation was read for runs %v; want once, before its pause", got)
	}
	if got := reader.asked(); len(got) != 1 || got[0] != 801 {
		t.Errorf("the other installation was read for runs %v; want its run 801 while the first waits", got)
	}
}

// THE FOURTH PASS ORDERS THE NEWEST PAGE BY EACH RUN'S OLDEST JOB (#519): run 701's jobs are the newest
// and the oldest, so it is read before run 702, whose one job is between them.
func TestTheFourthPassOrdersRunsByTheirOldestJob(t *testing.T) {
	t.Parallel()

	p := startedInRunsOf(t, 701, 702, 701)
	reader := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api"}
	s := New(p.a, reader, []config.Tier{tier(p.l.tier)}, "test", nil)
	targets := map[string]Target{p.l.tier: {Config: config.GitHubTarget{Name: "acme"}, Provisioner: reader}}
	sweep := newRepositoryProofSweep()
	sweep.passes = repositoryProofBacklogFirst - 1

	s.proveRepositoriesOnce(t.Context(), targets, sweep, time.Now())
	if got := reader.asked(); len(got) != 1 || got[0] != 701 {
		t.Errorf("the fourth pass read runs %v; want run 701, whose job is the oldest", got)
	}
}

// A COMPLETION CONTRIBUTES NO RUN (#519): a pooled runner's completion, with no start seen, names its
// repository and a run, which is not kept, so the job is never asked for by its assignment or that run.
func TestACompletionWithNoStartContributesNoRun(t *testing.T) {
	t.Parallel()

	p := newRunnerlessPool(t, job11)
	own := p.launchedFor11(t)

	completed := job11
	completed.RunID = 909
	completed.RunnerID, completed.RunnerName = 77, own.RunnerName
	completed.Owner, completed.Repository, completed.Result = "acme", "api", "Succeeded"
	if err := p.l.handle(t.Context(), &Message{MessageID: 2, Completed: []dispatch.Job{completed},
		Statistics: &Statistics{TotalAssignedJobs: 0}}); err != nil {
		t.Fatalf("the completion was refused: %v", err)
	}

	rec, err := p.a.Job(t.Context(), own.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Repo != "acme/api" || rec.GitHubRunID != 0 {
		t.Fatalf("the completion recorded repository %q and run %d; want its repository and no run",
			rec.Repo, rec.GitHubRunID)
	}

	reader := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api"}
	s := New(p.a, reader, []config.Tier{tier(p.l.tier)}, "test", nil)
	targets := map[string]Target{p.l.tier: {Config: config.GitHubTarget{Name: "acme"}, Provisioner: reader}}
	s.proveRepositoriesOnce(t.Context(), targets, newRepositoryProofSweep(), time.Now())
	if got := reader.asked(); len(got) != 0 {
		t.Errorf("the sweep read runs %v for a job whose start it never saw", got)
	}
}

// fallingBudgetReader is a runRecordReader whose installation states a full budget to its first answers
// and its reserve after them, as another reader of the same installation would spend it.
type fallingBudgetReader struct {
	*runRecordReader

	full    int
	answers int
}

func (r *fallingBudgetReader) RESTHeadroom() (int64, int64, time.Time, bool) {
	r.answers++
	if r.answers > r.full {
		return 100, 5000, time.Now().Add(30 * time.Minute), true
	}

	return 5000, 5000, time.Now().Add(30 * time.Minute), true
}

// ONLY THE BACKLOG'S OWN SIGHT OF A RUN HOLDS ITS PLACE (#519): run 611, passed over on the newest page
// for its installation's spent slot, is held for the reserve by the time the backlog reaches it, so the
// backlog moves on rather than waiting at it.
func TestOnlyTheBacklogsOwnSightOfARunHoldsItsPlace(t *testing.T) {
	t.Parallel()

	p := startedInThreeRuns(t)
	reader := &fallingBudgetReader{runRecordReader: &runRecordReader{fakeProvisioner: &fakeProvisioner{},
		repository: "acme/api"}, full: 5}
	s := New(p.a, reader, []config.Tier{tier(p.l.tier)}, "test", nil)
	targets := map[string]Target{p.l.tier: {Config: config.GitHubTarget{Name: "acme"}, Provisioner: reader}}
	sweep := newRepositoryProofSweep()
	sweep.pageRows = 2
	now := time.Now()

	// PASS ONE (three answers, full): the newest page is 613 and 612, 613 is read and proved, and the
	// backlog's 611 waits for the slot it spent.
	s.proveRepositoriesOnce(t.Context(), targets, sweep, now)
	if sweep.cursor.Zero() {
		t.Fatal("the backlog's run passed over for its slot holds no place")
	}
	// PASS TWO: the newest page is 612 and 611; 612 is read, 611 passed over for the slot spent, and by
	// the backlog's sight of 611 its installation is down to its reserve.
	s.proveRepositoriesOnce(t.Context(), targets, sweep, now.Add(repositoryProofEvery))
	if got := reader.asked(); len(got) != 2 || got[0] != 613 || got[1] != 612 {
		t.Fatalf("two passes read runs %v; want 613, then 612", got)
	}
	if !sweep.cursor.Zero() {
		t.Error("the backlog waits at a run its own sight held for the reserve")
	}
}

// A TARGET REFUSED ITS CREDENTIAL WAITS BEHIND ITS INSTALLATION'S OTHERS (#519): two targets of one
// installation, one whose token GitHub refuses the run records and one it serves; the refused target's
// two runs are newer, yet after the refusal's pause the other's run is read, and once the refused target's
// own pause ends and its token is served its runs are read again.
func TestATargetRefusedItsCredentialWaitsBehindItsInstallationsOthers(t *testing.T) {
	t.Parallel()

	tiers := []config.Tier{tier("billet-4vcpu-a"), tier("billet-4vcpu-b")}
	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, tiers)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	now := time.Now()
	at := func(ago time.Duration) string {
		return now.Add(-ago).UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
	}
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, row := range []struct {
			lease, tier string
			run         int64
			ago         time.Duration
		}{
			{"a-704", "billet-4vcpu-a", 704, time.Minute},
			{"a-703", "billet-4vcpu-a", 703, 2 * time.Minute},
			{"b-801", "billet-4vcpu-b", 801, 3 * time.Minute},
		} {
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO job_history
				(lease_id, tier, queued_at, started_at, repo, github_run_id) VALUES ($1, $2, $3, $3, 'acme/api', $4)`,
				row.lease, row.tier, at(row.ago), row.run); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	refused := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api",
		err: errors.Join(ErrRunRecordRefused, ErrRunRecordCredentialRefused)}
	reader := &runRecordReader{fakeProvisioner: &fakeProvisioner{}, repository: "acme/api"}
	s := New(a, reader, tiers, "test", nil)
	targets := map[string]Target{
		"billet-4vcpu-a": {Config: config.GitHubTarget{Name: "acme", InstallationID: 22}, Provisioner: refused},
		"billet-4vcpu-b": {Config: config.GitHubTarget{Name: "beta", InstallationID: 22}, Provisioner: reader},
	}
	sweep := newRepositoryProofSweep()

	s.proveRepositoriesOnce(t.Context(), targets, sweep, now)
	if got := refused.asked(); len(got) != 1 || got[0] != 704 {
		t.Fatalf("the installation's one read went to runs %v; want the newest, 704, refused", got)
	}
	s.proveRepositoriesOnce(t.Context(), targets, sweep, now.Add(queueTimeRefused+repositoryProofEvery))
	if got := refused.asked(); len(got) != 1 {
		t.Errorf("the refused target was read again for runs %v within its pause", got)
	}
	if got := reader.asked(); len(got) != 1 || got[0] != 801 {
		t.Errorf("after the installation's pause the other target was read for runs %v; want its run 801", got)
	}

	// ITS TOKEN SERVED AGAIN, the refused target's runs are read once its own pause ends.
	refused.mu.Lock()
	refused.err = nil
	refused.mu.Unlock()
	s.proveRepositoriesOnce(t.Context(), targets, sweep, now.Add(2*queueTimeRefused+repositoryProofEvery))
	if got := refused.asked(); len(got) != 2 {
		t.Errorf("after its own pause the refused target was read for runs %v; want one more", got)
	}
}
