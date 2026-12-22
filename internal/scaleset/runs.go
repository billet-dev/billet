package scaleset

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	billetgithub "github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/server"
)

var _ server.RunEvidence = (*Client)(nil)

// WorkflowRun reads GitHub's record of one run through the target's App client.
func (c *Client) WorkflowRun(
	ctx context.Context, owner, repository string, runID int64,
) (server.WorkflowRun, error) {
	evidence, err := c.runEvidence()
	if err != nil {
		return server.WorkflowRun{}, fmt.Errorf("scaleset: %w: %w", server.ErrRunRecordRefused, err)
	}
	run, err := evidence.WorkflowRun(ctx, owner, repository, runID)
	if err != nil {
		return server.WorkflowRun{}, runRecordError(err)
	}

	out := server.WorkflowRun{
		ID: run.ID, Event: run.Event, HeadBranch: run.HeadBranch,
		HeadRepository: run.HeadRepository, Repository: run.Repository,
		Path: run.Path, HeadSHA: run.HeadSHA,
	}
	for _, pr := range run.PullRequests {
		out.PullRequests = append(out.PullRequests, server.RunPullRequest{Number: pr.Number, Base: pr.Base})
	}
	for _, called := range run.ReferencedWorkflows {
		out.ReferencedWorkflows = append(out.ReferencedWorkflows,
			server.ReferencedWorkflow{Path: called.Path, SHA: called.SHA})
	}

	return out, nil
}

var _ server.RunIdentities = (*Client)(nil)

// RunIdentity reads whose a run is, by GitHub's ids, through the target's App client,
// following no redirect (#519).
func (c *Client) RunIdentity(ctx context.Context, owner, repository string, runID int64) (server.RunIdentity, error) {
	reader, ok := c.policy.(billetgithub.RunIdentities)
	if c.policy == nil || !ok {
		return server.RunIdentity{}, fmt.Errorf("scaleset: %w: %w", server.ErrRunRecordRefused,
			billetgithub.ErrRunEvidenceUnavailable)
	}
	run, err := reader.RunIdentity(ctx, owner, repository, runID)
	if err != nil {
		return server.RunIdentity{}, runRecordError(err)
	}

	pulls := alloc.RunPullRequests{Read: run.PullRequestsRead}
	for _, pr := range run.PullRequests {
		pulls.List = append(pulls.List, alloc.RunPullRequest{Number: pr.Number, BaseRepositoryID: pr.BaseRepositoryID})
	}

	return server.RunIdentity{ID: run.ID, Repository: run.Repository, RepositoryID: run.RepositoryID,
		OwnerID: run.OwnerID, PullRequests: pulls}, nil
}

// DefaultBranch reads a repository's current default branch.
func (c *Client) DefaultBranch(ctx context.Context, owner, repository string) (string, error) {
	evidence, err := c.runEvidence()
	if err != nil {
		return "", fmt.Errorf("scaleset: %w: %w", server.ErrRunRecordRefused, err)
	}
	branch, err := evidence.DefaultBranch(ctx, owner, repository)
	if err != nil {
		return "", runRecordError(err)
	}

	return branch, nil
}

// runRecordError says which failures of a run record's read GitHub refused
// (server.ErrRunRecordRefused): the App refused (401, a 403 that is not a rate
// limit), not found or gone (404, 410), moved for good (301, 308, which the
// client does not follow), or no run evidence to read it with. A rate limit, a
// 5xx, a temporary redirect, a transport failure or a timeout may answer next
// time, and is left as it is. A refusal is a no that is not held long
// (nodeplane's answerRefused): GitHub's 404 or 401 may yet be catching up.
func runRecordError(err error) error {
	answer, ok := errors.AsType[*billetgithub.APIError](err)
	refused := ok && !answer.RateLimited && (answer.Status == http.StatusUnauthorized ||
		answer.Status == http.StatusForbidden || answer.Status == http.StatusNotFound ||
		answer.Status == http.StatusGone || answer.Status == http.StatusMovedPermanently ||
		answer.Status == http.StatusPermanentRedirect)
	// A CREDENTIAL OR A PERMISSION REFUSED IS THE INSTALLATION'S, which a background reader pauses
	// whole rather than asking run after run (#519); it is refused too.
	if ok && !answer.RateLimited && (answer.Status == http.StatusUnauthorized || answer.Status == http.StatusForbidden) {
		return fmt.Errorf("scaleset: %w: %w: %w", server.ErrRunRecordRefused, server.ErrRunRecordCredentialRefused, err)
	}
	if refused || errors.Is(err, billetgithub.ErrRunEvidenceUnavailable) {
		return fmt.Errorf("scaleset: %w: %w", server.ErrRunRecordRefused, err)
	}
	// A RATE LIMIT IS THE INSTALLATION'S, which a background reader pauses whole.
	if ok && answer.RateLimited {
		return fmt.Errorf("scaleset: %w: %w", server.ErrRunRecordThrottled, err)
	}

	return fmt.Errorf("scaleset: %w", err)
}

var _ server.QueueTimes = (*Client)(nil)

// RunJobs reads when GitHub queued each job of a run and the commit it ran on, by
// runner name, through the target's App client. A throttle is
// server.ErrQueueTimesThrottled and a refused credential or permission
// server.ErrQueueTimesRefused, which the sweep pauses the App installation for rather
// than the one run.
func (c *Client) RunJobs(
	ctx context.Context, owner, repository string, runID int64,
) (map[string]server.RunJob, error) {
	reader, ok := c.policy.(billetgithub.QueueTimes)
	if c.policy == nil || !ok {
		return nil, billetgithub.ErrRunEvidenceUnavailable
	}
	records, err := reader.RunJobs(ctx, owner, repository, runID)
	if err == nil {
		jobs := make(map[string]server.RunJob, len(records))
		for name, record := range records {
			jobs[name] = server.RunJob{QueuedAt: record.QueuedAt, StartedAt: record.StartedAt,
				HeadSHA: record.HeadSHA, HeadBranch: record.HeadBranch, RunAttempt: record.RunAttempt}
		}

		return jobs, nil
	}

	return nil, installationError(err, server.ErrQueueTimesThrottled, server.ErrQueueTimesRefused)
}

// installationError says whether GitHub's answer stops the App installation rather
// than the one request: a throttle wraps throttled, and a refused credential or
// permission refused. The one reading of those two answers, for every sweep that
// pauses an installation on them.
func installationError(err, throttled, refused error) error {
	answer, ok := errors.AsType[*billetgithub.APIError](err)
	switch {
	case ok && answer.RateLimited:
		return fmt.Errorf("scaleset: %w: %w", throttled, err)
	case ok && (answer.Status == http.StatusUnauthorized || answer.Status == http.StatusForbidden):
		return fmt.Errorf("scaleset: %w: %w", refused, err)
	default:
		return fmt.Errorf("scaleset: %w", err)
	}
}

var _ server.RunJobSteps = (*Client)(nil)

// RunJobSteps reads every job of a run with its steps, by runner name, for an alert
// rule that names a step, through the target's App client, in one read of the run.
func (c *Client) RunJobSteps(ctx context.Context, owner, repository string, runID int64,
) (map[string]server.RunnerSteps, error) {
	records, ok := c.policy.(billetgithub.RunJobRecords)
	if c.policy == nil || !ok {
		return nil, billetgithub.ErrRunEvidenceUnavailable
	}

	jobs, err := records.RunnerJobs(ctx, owner, repository, runID)
	if err != nil {
		return nil, fmt.Errorf("scaleset: %w", err)
	}

	out := make(map[string]server.RunnerSteps, len(jobs))
	for runner, job := range jobs {
		record := server.RunnerSteps{Completed: job.Status == billetgithub.RunStatusCompleted}
		for _, step := range job.Steps {
			record.Steps = append(record.Steps, server.JobStep{Name: step.Name, Conclusion: step.Conclusion})
		}
		out[runner] = record
	}

	return out, nil
}

var _ server.RunRunners = (*Client)(nil)

// RunnerStates reads each job of a run by the name of its runner, with its id and
// status, through the target's App client, in one read of the run: what proves a
// lease's job before JobStarted binds it (#948). A name two jobs share is left out,
// as RunnerJobs leaves it.
func (c *Client) RunnerStates(ctx context.Context, owner, repository string, runID int64,
) (map[string]server.RunJobState, error) {
	records, ok := c.policy.(billetgithub.RunJobRecords)
	if c.policy == nil || !ok {
		return nil, billetgithub.ErrRunEvidenceUnavailable
	}

	jobs, err := records.RunnerJobs(ctx, owner, repository, runID)
	if err != nil {
		return nil, fmt.Errorf("scaleset: %w", err)
	}

	out := make(map[string]server.RunJobState, len(jobs))
	for runner, job := range jobs {
		out[runner] = server.RunJobState{JobID: job.ID, Status: job.Status}
	}

	return out, nil
}

var _ server.RunReruns = (*Client)(nil)

// LatestAttempt reads the attempt a run is on through the target's App client and,
// once the run is completed, its jobs in the server's terms.
func (c *Client) LatestAttempt(ctx context.Context, owner, repository string, runID int64,
) (server.RunAttempt, error) {
	reruns, err := c.runReruns()
	if err != nil {
		return server.RunAttempt{}, err
	}
	attempt, err := reruns.LatestAttempt(ctx, owner, repository, runID)
	if err != nil {
		return server.RunAttempt{}, rerunError(err)
	}

	out := server.RunAttempt{Completed: attempt.Status == billetgithub.RunStatusCompleted, Attempt: attempt.Attempt}
	for i := range attempt.Jobs {
		job := &attempt.Jobs[i]
		out.Jobs = append(out.Jobs, server.AttemptJob{ID: job.ID, RunnerName: job.RunnerName, Attempt: job.RunAttempt,
			RunnerLost: job.RunnerLost(), Failed: job.Failed()})
	}

	return out, nil
}

// RerunFailedJobs asks GitHub to run a run's failed jobs again.
func (c *Client) RerunFailedJobs(ctx context.Context, owner, repository string, runID int64) error {
	reruns, err := c.runReruns()
	if err != nil {
		return err
	}

	return rerunError(reruns.RerunFailedJobs(ctx, owner, repository, runID))
}

// RerunJob asks GitHub to run one job again.
func (c *Client) RerunJob(ctx context.Context, owner, repository string, jobID int64) error {
	reruns, err := c.runReruns()
	if err != nil {
		return err
	}

	return rerunError(reruns.RerunJob(ctx, owner, repository, jobID))
}

func (c *Client) runReruns() (billetgithub.RunReruns, error) {
	reruns, ok := c.policy.(billetgithub.RunReruns)
	if c.policy == nil || !ok {
		return nil, billetgithub.ErrRunEvidenceUnavailable
	}

	return reruns, nil
}

// rerunError says in the server's terms what stops a run's turn differently: a
// throttle and a refused credential pause the App installation rather than the one
// run, and a run already going is not a failure.
func rerunError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, billetgithub.ErrRunAlreadyRunning) {
		return fmt.Errorf("scaleset: %w: %w", server.ErrRerunRunning, err)
	}

	return installationError(err, server.ErrRerunThrottled, server.ErrRerunRefused)
}

// RESTBudget is the installation's REST budget as GitHub last stated it to the
// target's App client, false before any answer stated one or for a client
// built without the App's credentials.
func (c *Client) RESTBudget() (billetgithub.RESTBudget, bool) {
	account, ok := c.policy.(billetgithub.RESTAccount)
	if c.policy == nil || !ok {
		return billetgithub.RESTBudget{}, false
	}

	return account.RESTBudget()
}

// ObserveREST tells o of every request the target's App client makes with the
// installation's token.
func (c *Client) ObserveREST(o billetgithub.RESTObserver) {
	if account, ok := c.policy.(billetgithub.RESTAccount); c.policy != nil && ok {
		account.ObserveREST(o)
	}
}

var _ server.RESTHeadroom = (*Client)(nil)

// RESTHeadroom is the budget in the server's terms.
func (c *Client) RESTHeadroom() (int64, int64, time.Time, bool) {
	b, ok := c.RESTBudget()

	return b.Remaining, b.Limit, b.Reset, ok
}

func (c *Client) runEvidence() (billetgithub.RunEvidence, error) {
	evidence, ok := c.policy.(billetgithub.RunEvidence)
	if c.policy == nil || !ok {
		return nil, billetgithub.ErrRunEvidenceUnavailable
	}

	return evidence, nil
}

var _ server.RunQueue = (*Client)(nil)

// JobsNamed reads, through the target's App client, whether a run is over and, if not,
// what its latest attempt's jobs of one name are doing, in the server's terms (#911).
func (c *Client) JobsNamed(ctx context.Context, owner, repository string, runID int64, name string,
) (server.NamedJobs, error) {
	queue, ok := c.policy.(billetgithub.RunQueue)
	if c.policy == nil || !ok {
		return server.NamedJobs{}, billetgithub.ErrRunEvidenceUnavailable
	}
	jobs, err := queue.JobsNamed(ctx, owner, repository, runID, name)
	if err != nil {
		return server.NamedJobs{}, installationError(err, server.ErrRerunThrottled, server.ErrRerunRefused)
	}

	out := server.NamedJobs{Completed: jobs.Completed}
	for _, job := range jobs.Jobs {
		if job.Status == billetgithub.JobStatusQueued && job.RunnerName == "" {
			out.Unstarted++
		} else {
			out.Taken++
		}
	}

	return out, nil
}

var _ server.RunRecovery = (*Client)(nil)

// QueuedAttempt reads, through the target's App client, whether a run is over, the
// attempt it is on and, unless it is over, every job of that attempt, in the
// server's terms (#911).
func (c *Client) QueuedAttempt(ctx context.Context, owner, repository string, runID int64,
) (server.QueuedAttempt, error) {
	recoverer, err := c.strandedRecoverer()
	if err != nil {
		return server.QueuedAttempt{}, err
	}
	attempt, err := recoverer.QueuedAttempt(ctx, owner, repository, runID)
	if err != nil {
		return server.QueuedAttempt{}, installationError(err, server.ErrRerunThrottled, server.ErrRerunRefused)
	}

	out := server.QueuedAttempt{Completed: attempt.Completed, Cancelled: attempt.Cancelled, Attempt: attempt.Attempt}
	for _, job := range attempt.Jobs {
		out.Jobs = append(out.Jobs, server.QueuedJob{Name: job.Name, Attempt: job.Attempt,
			Unstarted: job.Status == billetgithub.JobStatusQueued && job.RunnerName == "",
			Done:      job.Status == billetgithub.RunStatusCompleted})
	}

	return out, nil
}

// CancelRun asks GitHub to cancel a run, in the server's terms: a run already over
// is server.ErrRunCompleted.
func (c *Client) CancelRun(ctx context.Context, owner, repository string, runID int64) error {
	recoverer, err := c.strandedRecoverer()
	if err != nil {
		return err
	}
	err = recoverer.CancelRun(ctx, owner, repository, runID)
	switch {
	case errors.Is(err, billetgithub.ErrRunAlreadyCompleted):
		return fmt.Errorf("scaleset: %w: %w", server.ErrRunCompleted, err)
	case errors.Is(err, billetgithub.ErrNotSent):
		return fmt.Errorf("scaleset: %w: %w", server.ErrNotSent, err)
	}

	// ANY 4XX IS GITHUB'S OWN REFUSAL, which cancelled nothing, beside what it says
	// about the installation: a 401, a 403 or a throttle still pauses it.
	mapped := rerunError(err)
	if api, ok := errors.AsType[*billetgithub.APIError](err); ok && api.Status >= http.StatusBadRequest &&
		api.Status < http.StatusInternalServerError {
		return fmt.Errorf("%w: %w", server.ErrCancelRefused, mapped)
	}

	return mapped
}

func (c *Client) strandedRecoverer() (billetgithub.StrandedRecoverer, error) {
	recoverer, ok := c.policy.(billetgithub.StrandedRecoverer)
	if c.policy == nil || !ok {
		return nil, billetgithub.ErrRunEvidenceUnavailable
	}

	return recoverer, nil
}
