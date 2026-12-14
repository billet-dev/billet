package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/guestcheckout"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/schedulectl"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// newScheduleController is the controller's schedule controller (#1321), over the ledger,
// the workspace controller's requests (which prove a run's owner and ask its workspace's
// removal), the node plane's relay (which reads a run's agent and checkout from its guest)
// and the workspaces Apps (which read its branch's pull request from GitHub).
func newScheduleController(cfg *config.Config, a *alloc.Allocator, plane *nodeplane.Plane,
	requests *workspacectl.Requests, steering ...schedulectl.Option,
) (*schedulectl.Controller, error) {
	block := cfg.Server.Workspaces

	return schedulectl.New(schedulectl.Deps{
		Alloc: a, Proofs: requests, Removals: requests,
		Agents:       scheduleAgents{read: newAgentReader(a, plane).read},
		Branches:     scheduleBranches{read: (&checkoutReader{computes: a, plane: plane}).read},
		PullRequests: schedulePulls{access: NewWorkspaceAccess(cfg)},
		Publishes:    schedulePublishes{computes: a, plane: plane},
		Settings:     block.ScheduleSettings(),
		Homes:        block.Homes != nil,
		Log:          slog.Default(),
	}, steering...)
}

// scheduleAgents is the edge's read of a workspace's agent, in the controller's words: only
// a read the guest answered is one, and its time is the guest's clock.
type scheduleAgents struct {
	read func(ctx context.Context, ws workspace.Workspace) apiwire.AgentState
}

func (s scheduleAgents) AgentState(ctx context.Context, ws workspace.Workspace) schedulectl.Agent {
	got := s.read(ctx, ws)
	if got.Read != apiwire.AgentRead {
		return schedulectl.Agent{}
	}

	at, err := time.Parse(time.RFC3339, got.At)
	if err != nil && got.At != "" {
		return schedulectl.Agent{}
	}

	// A FINISH LATCHED BEFORE A RESTART (#1464) IS ITS GUEST'S WORD, AS THE REST IS: one whose time
	// is not one is no read at all.
	var finishedAt time.Time

	if got.FinishedAttempt != "" {
		if finishedAt, err = time.Parse(time.RFC3339, got.FinishedAt); err != nil {
			return schedulectl.Agent{}
		}
	}

	return schedulectl.Agent{Read: true, Session: string(got.Session), State: string(got.State),
		Event: string(got.Event), At: at,
		Restarts: got.Restarts, Replaced: got.Replaced, FinishedAttempt: got.FinishedAttempt,
		FinishedAt: finishedAt, StartRequest: got.StartRequest, StartOutcome: string(got.StartOutcome)}
}

// scheduleBranches is the edge's read of a workspace's checkout, its branch alone: the
// guest's claim.
type scheduleBranches struct {
	read func(ctx context.Context, ws workspace.Workspace) (api.Checkout, error)
}

func (s scheduleBranches) Branch(ctx context.Context, ws workspace.Workspace) (string, bool) {
	got, err := s.read(ctx, ws)
	if err != nil {
		return "", false
	}

	return got.Branch, true
}

// schedulePullsBound bounds one run's read of its branch at GitHub.
const schedulePullsBound = 15 * time.Second

// schedulePulls asks GitHub, through the repository's workspaces App, about a run's branch:
// anything but its definite answer is unknown.
type schedulePulls struct {
	access pullRequestAccess
}

// pullRequestAccess is what schedulePulls asks GitHub through: a *WorkspaceAccess.
type pullRequestAccess interface {
	BranchState(ctx context.Context, repository string, repositoryID int64, branch string) (github.BranchState, error)
	OpenPullRequest(ctx context.Context, req github.WorkspaceRequest, ask github.PullRequestAsk,
	) (github.OpenedPullRequest, error)
	CommitOf(ctx context.Context, repository string, repositoryID int64, ref string) (string, error)
	RunCommitsOf(ctx context.Context, repository string, repositoryID int64, from, head string,
	) (github.RunCommits, error)
}

// StartOf is the commit ref names now, GitHub's word, else could-not-tell (#1425).
func (s schedulePulls) StartOf(ctx context.Context, repository string, repositoryID int64, ref string,
) schedulectl.Start {
	ctx, cancel := context.WithTimeout(ctx, schedulePullsBound)
	defer cancel()

	commit, err := s.access.CommitOf(ctx, repository, repositoryID, ref)
	if err != nil {
		return schedulectl.Start{Err: err}
	}

	return schedulectl.Start{Told: true, Commit: commit}
}

// Compare is GitHub's comparison of head with from, both whole commits, else could-not-tell
// (#1425).
func (s schedulePulls) Compare(ctx context.Context, repository string, repositoryID int64, from, head string,
) schedulectl.Compared {
	ctx, cancel := context.WithTimeout(ctx, schedulePullsBound)
	defer cancel()

	got, err := s.access.RunCommitsOf(ctx, repository, repositoryID, from, head)
	if err != nil {
		return schedulectl.Compared{}
	}

	out := schedulectl.Compared{Told: true, Status: got.Status, Listed: got.Listed}
	for _, c := range got.Commits {
		out.Commits = append(out.Commits, schedulectl.CommitBy{AuthorEmail: c.AuthorEmail,
			CommitterEmail: c.CommitterEmail, AuthorID: c.AuthorID, CommitterID: c.CommitterID})
	}

	return out
}

func (s schedulePulls) Find(ctx context.Context, repository string, repositoryID int64, branch string,
) schedulectl.PullRequest {
	ctx, cancel := context.WithTimeout(ctx, schedulePullsBound)
	defer cancel()

	got, err := s.access.BranchState(ctx, repository, repositoryID, branch)
	if err != nil {
		return schedulectl.PullRequest{Pushed: schedule.Unknown}
	}

	if !got.Pushed {
		return schedulectl.PullRequest{Pushed: schedule.NotPushed, DefaultBranch: got.DefaultBranch}
	}

	return schedulectl.PullRequest{Pushed: schedule.Pushed, Head: got.Head, Number: got.PRNumber, URL: got.PRURL,
		Open: got.PROpen, DefaultBranch: got.DefaultBranch}
}

// Open opens a run's pull request: GitHub's 201 is the one opened, its 422 for an open one
// already there or for a head with nothing to merge is said as such, an owner GitHub no longer
// lets write is refused, and anything else is could-not-tell.
func (s schedulePulls) Open(ctx context.Context, ask schedulectl.OpenAsk) schedulectl.Opened {
	ctx, cancel := context.WithTimeout(ctx, schedulePullsBound)
	defer cancel()

	got, err := s.access.OpenPullRequest(ctx, github.WorkspaceRequest{Repository: ask.Repository,
		RepositoryID: ask.RepositoryID, OrgID: ask.OrganisationID, UserID: ask.OwnerID},
		github.PullRequestAsk{Repository: ask.Repository, RepositoryID: ask.RepositoryID, Head: ask.Head,
			Base: ask.Base, Title: ask.Title, Body: ask.Body})

	switch {
	case err == nil:
		return schedulectl.Opened{Told: true, Number: got.Number, URL: got.URL}
	case errors.Is(err, github.ErrPullRequestExists):
		return schedulectl.Opened{Told: true, Exists: true}
	case errors.Is(err, github.ErrNoCommitsBetween):
		return schedulectl.Opened{Told: true, Refused: schedule.PublishNoCommits}
	case errors.Is(err, github.ErrHeadIsBase):
		return schedulectl.Opened{Told: true, Refused: schedule.PublishBaseBranch}
	case errors.Is(err, github.ErrNoWriteAccess):
		return schedulectl.Opened{Told: true, Refused: schedule.PublishNoWriteAccess}
	}

	return schedulectl.Opened{}
}

// schedulePublishes reads and pushes a run's branch through its guest's checkout service, over
// the node's publish stream (#1321): only a running workspace's current compute is reached.
type schedulePublishes struct {
	computes checkoutComputes
	plane    previewStreams
}

// Head is the commit branch points at in ws's checkout.
func (s schedulePublishes) Head(ctx context.Context, ws workspace.Workspace, branch string,
) schedulectl.PublishAnswer {
	return s.ask(ctx, ws, branch, false)
}

// Push pushes branch from ws's checkout.
func (s schedulePublishes) Push(ctx context.Context, ws workspace.Workspace, branch string,
) schedulectl.PublishAnswer {
	return s.ask(ctx, ws, branch, true)
}

// ask opens one publish stream and reads the guest's one answer within its bound. A node or a
// golden too old to publish is refused for good; a guest's refusal is read from its closed
// set; anything else is could-not-tell.
func (s schedulePublishes) ask(ctx context.Context, ws workspace.Workspace, branch string, push bool,
) schedulectl.PublishAnswer {
	if ws.State != workspace.StateRunning || ws.CurrentCompute == "" {
		return schedulectl.PublishAnswer{}
	}

	cmp, err := s.computes.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil {
		return schedulectl.PublishAnswer{}
	}

	ctx, cancel := context.WithTimeout(ctx, guestcheckout.PublishAnswerBound+5*time.Second)
	defer cancel()

	stream, err := s.plane.OpenNodeStream(ctx, cmp.Node, nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspacePublish,
		Compute: cmp.ID, Branch: branch, Push: push})
	if err != nil {
		return publishOpenRefused(err)
	}
	defer stream.Close()

	// THE READ ENDS WITH ITS BOUND, whatever the guest does: the stream is closed under it.
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()

	got, err := guestcheckout.ReadPublish(stream)
	if err != nil {
		return schedulectl.PublishAnswer{}
	}

	if got.State == guestcheckout.PublishRefused {
		return publishRefused(got.Why)
	}

	return schedulectl.PublishAnswer{Told: true, Head: got.Head}
}

// publishOpenRefused is an open's refusal: a node or a golden too old to publish is said for
// good; anything else is could-not-tell.
func publishOpenRefused(err error) schedulectl.PublishAnswer {
	switch {
	case errors.Is(err, nodeplane.ErrChannelTooOld), errors.Is(err, nodeplane.ErrStreamUnknownKind):
		return schedulectl.PublishAnswer{Told: true, Refused: schedule.PublishNodeTooOld}
	case errors.Is(err, nodeplane.ErrStreamGoldenTooOld):
		return schedulectl.PublishAnswer{Told: true, Refused: schedule.PublishGoldenTooOld}
	}

	return schedulectl.PublishAnswer{}
}

// publishRefused is a guest's refusal in the run's words: those that say what the checkout is
// are refusals for good; those that say only that it could not be done now (the network, a
// push under way, a branch read that moved, a checkout not mounted, and git failing in words
// the guest does not know, which may be a push that landed) are could-not-tell.
func publishRefused(why string) schedulectl.PublishAnswer {
	refused := map[string]string{
		guestcheckout.PublishRejected:      schedule.PublishRejected,
		guestcheckout.PublishRemoteRefused: schedule.PublishRemoteRefused,
		guestcheckout.PublishLayout:        schedule.PublishLayout,
		guestcheckout.PublishAuth:          schedule.PublishAuth,
		guestcheckout.PublishRequest:       schedule.PublishGoldenTooOld,
	}[why]

	if refused == "" {
		return schedulectl.PublishAnswer{}
	}

	return schedulectl.PublishAnswer{Told: true, Refused: refused}
}
