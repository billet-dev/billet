package server

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
)

var (
	// ErrRunRecordThrottled is a read of a run's record GitHub's rate limit refused,
	// which a background reader pauses its App installation for rather than the one run.
	ErrRunRecordThrottled = errors.New("server: GitHub is rate-limiting this App installation's run reads")
	// ErrRunRecordCredentialRefused is a read of a run's record GitHub refused the App
	// with a 401 or a 403 that is not a rate limit: no `actions: read`, a revoked key
	// or a suspended App, which a background reader pauses its installation for too.
	ErrRunRecordCredentialRefused = errors.New("server: GitHub refused this App installation the run records")
)

// RunIdentities reads whose a run is (#519). A target's Provisioner implements it over
// the App's REST client, following no redirect.
type RunIdentities interface {
	RunIdentity(ctx context.Context, owner, repository string, runID int64) (RunIdentity, error)
}

// RunIdentity is GitHub's word on whose a run is: the run, its repository's full name,
// and GitHub's ids for the repository and its owner.
type RunIdentity struct {
	ID           int64
	Repository   string
	RepositoryID int64
	OwnerID      int64
	// PullRequests is what the same record lists of the run's pull requests, and whether that
	// list was read at all (#519): not read is never "none".
	PullRequests alloc.RunPullRequests
}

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
	// below holds it back before any of them is short. At one, a run on both pages is
	// read once, since its second sight finds its installation's slot spent; a larger
	// cap needs the run deduplicated across the pages first.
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
	// passes counts the passes made, which decide when the backlog goes first.
	passes int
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
	reader       RunIdentities
	// from is the cursor its page may be read again from to reach it, oldest the place
	// on its page of the run's oldest job there, and backlog whether that page is the
	// backlog's.
	from    alloc.RepositoryProofCursor
	oldest  int
	backlog bool
}

// repositoryProofBacklogFirst is how often a pass reads the backlog before the newest
// jobs: every fourth, so a stream of new runs never keeps an installation's slot from
// the fortnight behind them.
const repositoryProofBacklogFirst = 4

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

	fresh, backlog, ok := s.gatherRepositoryProofWork(ctx, targets, sweep, now)
	if !ok {
		return
	}
	sweep.passes++
	work := append(append([]repositoryProofWork{}, fresh...), backlog.work...)
	// EVERY FOURTH PASS THE OLDEST FIRST: the backlog, then the newest page from its oldest, so a
	// stream of new runs never keeps an installation's slot from one behind them, on a page of their own
	// or on theirs.
	if sweep.passes%repositoryProofBacklogFirst == 0 {
		oldestFirst := slices.Clone(fresh)
		slices.SortStableFunc(oldestFirst, func(a, b repositoryProofWork) int { return cmp.Compare(b.oldest, a.oldest) })
		work = append(slices.Clone(backlog.work), oldestFirst...)
	}

	budgets := installationBudgets(targets)
	read := map[string]int{}
	attempted := map[repositoryProofRun]bool{}
	// waiting is each run passed over only because its installation spent this pass's slot,
	// which the backlog holds its place for; a run paused or held for the reserve is not.
	waiting := map[repositoryProofRun]bool{}
	for _, w := range work {
		if ctx.Err() != nil {
			break
		}
		if now.Before(sweep.paused[w.installation]) || now.Before(sweep.paused[refusedTarget(w.run.tier)]) {
			continue
		}
		// THE RESERVE FIRST: a run held for it holds no place, even after this pass's read
		// brought its installation down to it.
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
		if read[w.installation] == repositoryProofRunsPerInstallation {
			// ONLY THE BACKLOG'S OWN SIGHT OF A RUN HOLDS ITS PLACE: one passed over on the
			// newest page may be held for the reserve by the time the backlog reaches it.
			if w.backlog {
				waiting[w.run] = true
			}

			continue
		}
		read[w.installation]++
		attempted[w.run] = true
		if err := s.proveRun(ctx, w); err != nil {
			s.backOffRepositoryProof(sweep, w, err, now)

			continue
		}
		delete(sweep.retries, w.run)
	}

	// THE BACKLOG RESUMES AT THE FIRST OF ITS RUNS PASSED OVER FOR WANT OF A SLOT, so such a run is read
	// on a later pass rather than paged past; one paused or held for the reserve does not hold it, since
	// another installation's runs behind it may be read meanwhile; past its last, where its page ended.
	sweep.cursor = backlog.end
	for _, w := range backlog.work {
		if waiting[w.run] && !attempted[w.run] {
			sweep.cursor = w.from

			break
		}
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
	case errors.Is(err, ErrRunRecordCredentialRefused):
		sweep.paused[w.installation] = now.Add(queueTimeRefused)
		// AND ITS TARGET TWICE AS LONG: a token of one target may lack what another of the same
		// installation holds, and the refused target's runs would otherwise take the first read
		// after every pause, so another target's runs would never be read.
		sweep.paused[refusedTarget(w.run.tier)] = now.Add(2 * queueTimeRefused)
		s.log.Warn("GitHub refused this App installation the run records; the App needs `actions: read`, "+
			"and a revoked key or a suspended App is refused the same way; jobs' repositories stay unproved "+
			"until it can read them", "tier", w.run.tier, "installation", w.installation, "after", queueTimeRefused,
			"error", err)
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

// refusedTarget is the key a tier's target is paused under in a sweep's pauses, apart
// from any installation's.
func refusedTarget(tier string) string { return "refused tier " + tier }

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
	record, err := w.reader.RunIdentity(ctx, owner, name, w.run.run)
	if err != nil {
		return err
	}
	// THE RECORD IS THE RUN ASKED, OF THE REPOSITORY ASKED: anything else proves nothing.
	if record.ID != w.run.run || !strings.EqualFold(record.Repository, w.run.repository) {
		return errRunElsewhere
	}
	_, err = s.alloc.RecordRepositoryProof(ctx, w.run.repository, w.run.run, record.RepositoryID, record.OwnerID,
		record.PullRequests)

	return err
}

// backlogWork is the runs a pass gathered from the backlog's page, and where the backlog
// resumes once every one of them was read.
type backlogWork struct {
	work []repositoryProofWork
	end  alloc.RepositoryProofCursor
}

// gatherRepositoryProofWork is the runs a pass may read now: those of the newest page,
// and apart those of the backlog's page, read from where the last pass left it, which
// moves on and back to the newest once it reaches the window's oldest. Each page's runs
// are each gathered once. False is a ledger read that failed.
func (s *Server) gatherRepositoryProofWork(ctx context.Context, targets map[string]Target,
	sweep *repositoryProofSweep, now time.Time,
) ([]repositoryProofWork, backlogWork, bool) {
	since := now.Add(-repositoryProofWindow)

	// page reads one page from from, its runs each with the cursor the page may be read
	// again from to reach it, and says where the page ended and whether it reached the oldest.
	page := func(from alloc.RepositoryProofCursor) ([]repositoryProofWork, alloc.RepositoryProofCursor, bool, bool) {
		jobs, err := s.alloc.JobsAwaitingRepositoryProof(ctx, since, now, from, sweep.pageRows)
		if err != nil {
			s.log.Warn("could not list the jobs awaiting their repository's proof; trying again", "error", err)
			return nil, from, false, false
		}
		var work []repositoryProofWork
		// EACH PAGE'S RUNS ONCE, at its newest job, knowing its oldest; a run on both pages is read
		// once, since its second sight finds its installation's slot spent.
		seen := map[repositoryProofRun]int{}
		before := from
		for i := range jobs {
			job := &jobs[i]
			target, ok := targets[job.Tier]
			reader, isReader := target.Provisioner.(RunIdentities)
			run := repositoryProofRun{tier: job.Tier, repository: job.Repository, run: job.RunID}
			if at, dup := seen[run]; dup {
				work[at].oldest = i
			} else if ok && isReader && !now.Before(sweep.retries[run].after) {
				seen[run] = len(work)
				work = append(work, repositoryProofWork{run: run, installation: installationOf(target),
					reader: reader, from: before, oldest: i})
			}
			before = job.Cursor
		}
		if len(jobs) < sweep.pageRows {
			return work, alloc.RepositoryProofCursor{}, true, true
		}

		return work, jobs[len(jobs)-1].Cursor, false, true
	}

	fresh, next, done, ok := page(alloc.RepositoryProofCursor{})
	if !ok {
		return nil, backlogWork{}, false
	}
	// THE BACKLOG BEGINS BELOW THE NEWEST PAGE, which every pass reads anyway.
	from := sweep.cursor
	if from.Zero() {
		if done {
			return fresh, backlogWork{}, true
		}
		from = next
	}
	backlog, end, _, ok := page(from)
	if !ok {
		return nil, backlogWork{}, false
	}
	for i := range backlog {
		backlog[i].backlog = true
	}
	return fresh, backlogWork{work: backlog, end: end}, true
}
