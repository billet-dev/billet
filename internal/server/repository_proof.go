package server

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
)

// ErrRunRecordThrottled is a read of a run's record GitHub's rate limit refused, which
// a background reader pauses its App installation for rather than the one run.
var ErrRunRecordThrottled = errors.New("server: GitHub is rate-limiting this App installation's run reads")

const (
	// repositoryProofEvery is how often the proof sweep looks for jobs whose
	// repository's ids are not proved: often, since a job is shown to its readers
	// by them once they are required (#519), so a just-assigned job waits seconds.
	repositoryProofEvery = 15 * time.Second
	// repositoryProofWindow is how far back it proves: the series' retention, the
	// longest any of a job's detail is kept; a job older keeps no ids.
	repositoryProofWindow = 14 * 24 * time.Hour
	// One pass reads the newest page of repositoryProofPageRows jobs, then one more
	// from where the last pass stopped, so a backlog never hides a new job and is
	// paged through behind it.
	repositoryProofPageRows = 1_000
	// repositoryProofRunsPerInstallation is how many runs one pass reads through
	// one App installation: a run is one request, so 240 an hour an installation,
	// against a budget of at least 5,000 that the scale-set client, the runner-group
	// checks, the cache authority and the queue times share; and the reserve
	// below holds it back before any of them is short.
	repositoryProofRunsPerInstallation = 1
	// repositoryProofRetryFirst is the wait after a run's read failed or GitHub
	// did not give it, doubled after each until repositoryProofRetryMost: a run
	// GitHub refuses (its name now another repository's, the repository gone) is
	// asked again seldom, never in a loop.
	repositoryProofRetryFirst = time.Minute
	repositoryProofRetryMost  = 6 * time.Hour
)

// repositoryProofRun is one run of one repository name through one tier's App.
type repositoryProofRun struct {
	tier       string
	repository string
	run        int64
}

// repositoryProofSweep is what the sweep remembers between passes: each run's
// backoff, each installation paused by a throttle or a refusal, the installations
// held back for their reserve, and where the backlog's page resumes.
type repositoryProofSweep struct {
	retries  map[repositoryProofRun]queueTimeRetry
	paused   map[string]time.Time
	reserved map[string]bool
	cursor   alloc.RepositoryProofCursor
	pageRows int
}

func newRepositoryProofSweep() *repositoryProofSweep {
	return &repositoryProofSweep{retries: map[repositoryProofRun]queueTimeRetry{}, paused: map[string]time.Time{},
		reserved: map[string]bool{}, pageRows: repositoryProofPageRows}
}

// proveRepositories records GitHub's ids for the repository of every job assigned
// in the window, from each run's record, until ctx ends (#519). It decides nothing
// yet: a pass that fails is logged and the next one tries again.
func (s *Server) proveRepositories(ctx context.Context, targets map[string]Target) {
	sweep := newRepositoryProofSweep()
	tick := time.NewTicker(repositoryProofEvery)
	defer tick.Stop()

	for {
		s.proveRepositoriesOnce(ctx, targets, sweep, time.Now())

		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// repositoryProofWork is one run a pass will read, and through what.
type repositoryProofWork struct {
	run          repositoryProofRun
	installation string
	reader       RunEvidence
}

// proveRepositoriesOnce is one pass at now.
//
// ONE READ OF A RUN PROVES EVERY JOB OF IT under the name it was read by: GitHub's
// record of a run, asked by the run's id under the job's recorded owner/name, names
// the repository it belongs to by GitHub's ids, and a name now held by another
// repository answers not found, so nothing is ever taken from a lookup of a name.
func (s *Server) proveRepositoriesOnce(ctx context.Context, targets map[string]Target, sweep *repositoryProofSweep,
	now time.Time,
) {
	for run, retry := range sweep.retries {
		if now.Sub(retry.after) > repositoryProofWindow {
			delete(sweep.retries, run)
		}
	}

	work, ok := s.gatherRepositoryProofWork(ctx, targets, sweep, now)
	if !ok {
		return
	}
	budgets := installationBudgets(targets)
	read := map[string]int{}
	for _, w := range work {
		if ctx.Err() != nil {
			return
		}
		if read[w.installation] == repositoryProofRunsPerInstallation || now.Before(sweep.paused[w.installation]) {
			continue
		}
		if remaining, limit, reset, low := inReserve(budgets[w.installation], now); low {
			if !sweep.reserved[w.installation] {
				sweep.reserved[w.installation] = true
				s.log.Warn("this App installation's REST budget is down to its reserve; proving jobs' "+
					"repositories again when GitHub's next hour begins", "tier", w.run.tier,
					"installation", w.installation, "remaining", remaining, "limit", limit, "reset", reset)
			}
			continue
		}
		delete(sweep.reserved, w.installation)
		read[w.installation]++
		if err := s.proveRun(ctx, w); err != nil {
			s.backOffRepositoryProof(sweep, w, err, now)

			continue
		}
		delete(sweep.retries, w.run)
	}
}

// backOffRepositoryProof pauses an installation GitHub throttled or refused, and backs
// off a run whose read failed or was not given.
func (s *Server) backOffRepositoryProof(sweep *repositoryProofSweep, w repositoryProofWork, err error, now time.Time) {
	switch {
	case errors.Is(err, ErrRunRecordThrottled):
		sweep.paused[w.installation] = now.Add(queueTimeThrottled)
		s.log.Warn("GitHub is rate-limiting this App installation; proving jobs' repositories again later",
			"tier", w.run.tier, "installation", w.installation, "after", queueTimeThrottled, "error", err)
	default:
		retry := sweep.retries[w.run]
		retry.wait = min(max(2*retry.wait, repositoryProofRetryFirst), repositoryProofRetryMost)
		retry.after = now.Add(retry.wait)
		sweep.retries[w.run] = retry
		s.log.Debug("could not prove a run's repository; its jobs stay unproved and it is asked again later",
			"tier", w.run.tier, "repository", w.run.repository, "run", w.run.run, "after", retry.wait,
			"error", err)
	}
}

// errRunElsewhere is a run's record naming a repository other than the one it was
// read under, which proves nothing of the jobs recorded under that name.
var errRunElsewhere = errors.New("server: the run's record names another repository")

// proveRun reads one run's record and records its repository's ids on every job of
// the run under that name.
func (s *Server) proveRun(ctx context.Context, w repositoryProofWork) error {
	owner, name, ok := strings.Cut(w.run.repository, "/")
	if !ok {
		return errors.New("server: a job's repository is not owner/name")
	}
	record, err := w.reader.WorkflowRun(ctx, owner, name, w.run.run)
	if err != nil {
		return err
	}
	// THE RECORD IS THE RUN ASKED, OF THE REPOSITORY ASKED: anything else proves nothing.
	if record.ID != w.run.run || !strings.EqualFold(record.Repository, w.run.repository) {
		return errRunElsewhere
	}
	_, err = s.alloc.RecordRepositoryProof(ctx, w.run.repository, w.run.run, record.RepositoryID, record.OwnerID)

	return err
}

// gatherRepositoryProofWork is the runs a pass may read now, newest first, each
// once: the newest page, then a page from where the last pass stopped, which moves
// on and back to the newest once it reaches the window's oldest. False is a ledger
// read that failed.
func (s *Server) gatherRepositoryProofWork(ctx context.Context, targets map[string]Target,
	sweep *repositoryProofSweep, now time.Time,
) ([]repositoryProofWork, bool) {
	seen := map[repositoryProofRun]bool{}
	var work []repositoryProofWork
	since := now.Add(-repositoryProofWindow)

	page := func(from alloc.RepositoryProofCursor) (alloc.RepositoryProofCursor, bool, bool) {
		jobs, err := s.alloc.JobsAwaitingRepositoryProof(ctx, since, now, from, sweep.pageRows)
		if err != nil {
			s.log.Warn("could not list the jobs awaiting their repository's proof; trying again", "error", err)
			return from, false, false
		}
		for i := range jobs {
			job := &jobs[i]
			target, ok := targets[job.Tier]
			reader, isReader := target.Provisioner.(RunEvidence)
			run := repositoryProofRun{tier: job.Tier, repository: job.Repository, run: job.RunID}
			if !ok || !isReader || seen[run] || now.Before(sweep.retries[run].after) {
				continue
			}
			seen[run] = true
			work = append(work, repositoryProofWork{run: run, installation: installationOf(target), reader: reader})
		}
		if len(jobs) < sweep.pageRows {
			return alloc.RepositoryProofCursor{}, true, true
		}

		return jobs[len(jobs)-1].Cursor, false, true
	}

	next, done, ok := page(alloc.RepositoryProofCursor{})
	if !ok {
		return nil, false
	}
	switch {
	case sweep.cursor.Zero() && !done:
		// THE BACKLOG BEGINS BELOW THE NEWEST PAGE, which every pass reads anyway.
		sweep.cursor = next
	case !sweep.cursor.Zero():
		resumed, _, ok := page(sweep.cursor)
		if !ok {
			return nil, false
		}
		sweep.cursor = resumed
	}

	return work, true
}
