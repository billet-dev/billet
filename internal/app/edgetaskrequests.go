package app

import (
	"context"
	"errors"
	"net/http"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// A TASK AN MCP CLIENT ASKED, WAITING FOR ITS OWNER (#1623): recorded in the ledger, never asked of
// an agent from here but on its owner's confirmation, which carries out its recorded words alone.
// A confirm on a creating workspace rides its first launch while that is unsent
// (alloc.RideTaskRequest); one on a running workspace marks it delivering in the ledger before its
// guest is asked, and settles it as its guest answered: delivered under the start it accepted,
// waiting again on a definite refusal, or unknown where the answer was lost, which is never
// confirmed again.

var _ api.TaskRequests = (*edgeWorkspaces)(nil)

var (
	refuseTaskOpen = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "a task already waits for this workspace's owner; it confirms or discards that one first"}
	refuseTaskNotWaiting = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "that task is no longer the one waiting for this workspace's owner; show the workspace again"}
	refuseTaskNotRideable = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "this workspace is starting and its first launch can no longer carry the task; confirm it once " +
			"the workspace runs"}
	refuseTaskNotRunning = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "this workspace is neither starting nor running, so its agent is given no task; resume it first"}
	refuseTaskUnread = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "the workspace's waiting task could not be read; try again"}
)

// deliveringLapse is how long past its confirm a task may still be delivering: past it, the
// confirm that asked its guest ended before it recorded the answer, and the task is unknown.
const deliveringLapse = 2 * agentStartWait

// OpenTask is ws's task waiting for its owner or being delivered. ONE STILL DELIVERING PAST ITS
// LAPSE is settled unknown as it is read, never left open to hold back the next ask: whether its
// guest accepted it cannot be told.
func (e *edgeWorkspaces) OpenTask(ctx context.Context, ws workspace.Workspace) (workspace.TaskRequest, bool, error) {
	t, found, err := e.a.OpenTaskRequest(ctx, ws.ID)
	if err != nil || !found || t.State != workspace.TaskDelivering || e.now().Sub(t.DecidedAt) < deliveringLapse {
		return t, found, err
	}

	switch err := e.a.DecideTaskRequest(ctx, t.ID, alloc.TaskDecision{From: workspace.TaskDelivering,
		To: workspace.TaskUnknown, By: t.DecidedBy, Client: t.DecidedByClient, OwnHand: t.DecidedOwnHand,
		Detail: "its confirm ended before what its guest answered was recorded"}); {
	case err == nil, errors.Is(err, alloc.ErrTaskRequestMoved):
		// SETTLED, here or by its confirm meanwhile: read what is open now.
		return e.a.OpenTaskRequest(ctx, ws.ID)
	default:
		return workspace.TaskRequest{}, false, err
	}
}

// AskTask records ask for ws, waiting for its owner, under the name its token's client gave itself.
func (e *edgeWorkspaces) AskTask(ctx context.Context, ws workspace.Workspace, ask alloc.TaskAsk,
) (workspace.TaskRequest, error) {
	ask.WorkspaceID, ask.Client = ws.ID, e.clientOf(ctx, ask.Token)

	// ONE LEFT DELIVERING PAST ITS LAPSE IS SETTLED FIRST, so it holds back no new ask.
	if _, _, err := e.OpenTask(ctx, ws); err != nil {
		return workspace.TaskRequest{}, err
	}

	t, err := e.a.RecordTaskRequest(ctx, ask)
	if errors.Is(err, alloc.ErrTaskRequestOpen) {
		return workspace.TaskRequest{}, refuseTaskOpen
	}

	return t, workspaceRefusal(err, ws.Repository)
}

// CreateAsked creates a workspace as Create does, recording ask with it.
func (e *edgeWorkspaces) CreateAsked(ctx context.Context, owner api.WorkspaceOwner, repository, name, golden,
	ref, host, size string, ask alloc.TaskAsk,
) (workspace.Workspace, error) {
	if !e.req.Configured() {
		return workspace.Workspace{}, workspaceRefusal(workspacectl.ErrNotConfigured, repository)
	}

	organisation, _, ok := config.SplitRepository(repository)
	if !ok {
		return workspace.Workspace{}, &api.Refusal{Status: http.StatusBadRequest, Code: api.CodeBadRequest,
			Message: "repository is owner/name"}
	}

	ask.Client = e.clientOf(ctx, ask.Token)

	ws, err := e.req.Create(ctx, workspacectl.CreateRequest{Owner: owner.Login, Organisation: organisation,
		Repository: repository, Name: name, GoldenID: golden, By: owner.Login, OwnerID: owner.ID, Ref: ref,
		Host: host, Size: size, Asked: &ask})

	return ws, workspaceRefusal(err, repository)
}

// clientOf is the name the client of edge token id gave itself, its own claim; an unknown client's
// where it cannot be read.
func (e *edgeWorkspaces) clientOf(ctx context.Context, id string) string {
	if id == "" {
		return ""
	}

	t, err := e.a.EdgeToken(ctx, id)
	if err != nil {
		return ""
	}

	return t.ClientName
}

// waitingOf is ws's task id while it waits, or why it is refused.
func (e *edgeWorkspaces) waitingOf(ctx context.Context, ws workspace.Workspace, id string) (workspace.TaskRequest,
	error,
) {
	t, err := e.a.TaskRequest(ctx, id)

	switch {
	case errors.Is(err, alloc.ErrTaskRequestNotFound):
		return workspace.TaskRequest{}, refuseTaskNotWaiting
	case err != nil:
		return workspace.TaskRequest{}, refuseTaskUnread
	case t.WorkspaceID != ws.ID || t.State != workspace.TaskWaiting:
		return workspace.TaskRequest{}, refuseTaskNotWaiting
	}

	return t, nil
}

// ConfirmTask carries out ws's owner's confirmation of its waiting task id, the owner proved
// already: riding a creating workspace's first launch, or asking a running one's guest once.
func (e *edgeWorkspaces) ConfirmTask(ctx context.Context, ws workspace.Workspace, id string, interrupt bool,
	by api.Decider,
) (api.TaskConfirmed, error) {
	t, err := e.waitingOf(ctx, ws, id)
	if err != nil {
		return api.TaskConfirmed{}, err
	}

	// NEVER INTO A SCHEDULED RUN'S AGENT, whether it rides its launch or is its next turn.
	if err := e.heldBySchedule(ctx, ws); err != nil {
		return api.TaskConfirmed{}, err
	}

	switch ws.State {
	case workspace.StateCreating:
		switch err := e.a.RideTaskRequest(ctx, id, by.By, by.Client, by.OwnHand); {
		case errors.Is(err, alloc.ErrTaskNotRideable):
			return api.TaskConfirmed{}, refuseTaskNotRideable
		case errors.Is(err, alloc.ErrTaskRequestMoved), errors.Is(err, alloc.ErrTaskRequestNotFound):
			return api.TaskConfirmed{}, refuseTaskNotWaiting
		case err != nil:
			return api.TaskConfirmed{}, err
		}

		return api.TaskConfirmed{Rode: true, Mode: t.PermissionMode}, nil
	case workspace.StateRunning:
	default:
		return api.TaskConfirmed{}, refuseTaskNotRunning
	}

	return e.deliverTask(ctx, ws, t, interrupt, by)
}

// deliverTask asks ws's running guest t's recorded words once, t marked delivering first, and
// settles it as the guest answered.
func (e *edgeWorkspaces) deliverTask(ctx context.Context, ws workspace.Workspace, t workspace.TaskRequest,
	interrupt bool, by api.Decider,
) (api.TaskConfirmed, error) {
	// DELIVERING BEFORE ANYTHING IS ASKED: a confirm that dies after the ask leaves the task no
	// longer waiting, so it is never asked twice.
	if err := e.a.DecideTaskRequest(ctx, t.ID, alloc.TaskDecision{From: workspace.TaskWaiting,
		To: workspace.TaskDelivering, By: by.By, Client: by.Client, OwnHand: by.OwnHand}); err != nil {
		if errors.Is(err, alloc.ErrTaskRequestMoved) {
			return api.TaskConfirmed{}, refuseTaskNotWaiting
		}

		return api.TaskConfirmed{}, err
	}

	request, asked := e.GiveTask(ctx, ws, api.Task{Prompt: t.Prompt, Mode: schedule.PermissionMode(t.PermissionMode),
		Interrupt: interrupt})

	// WHAT THE GUEST ANSWERED, settled once: accepted, a definite no (waiting again, for its owner
	// to confirm once it may be given), or could-not-tell (never confirmed again).
	next, detail := workspace.TaskDelivered, ""

	if asked != nil {
		refused, definite := errors.AsType[*api.Refusal](asked)

		switch {
		case definite && refused != refuseAgentUnreached:
			next, detail = workspace.TaskWaiting, refused.Message
		default:
			next, detail = workspace.TaskUnknown, "whether its guest accepted it could not be told"
		}
	}

	settle := context.WithoutCancel(ctx)
	if err := e.a.DecideTaskRequest(settle, t.ID, alloc.TaskDecision{From: workspace.TaskDelivering, To: next,
		StartRequest: request, By: by.By, Client: by.Client, OwnHand: by.OwnHand, Detail: detail}); err != nil {
		return api.TaskConfirmed{}, errors.Join(asked, err)
	}

	if asked != nil {
		return api.TaskConfirmed{}, asked
	}

	return api.TaskConfirmed{Request: request, Mode: t.PermissionMode}, nil
}

// DiscardTask discards ws's waiting task id, by by.
func (e *edgeWorkspaces) DiscardTask(ctx context.Context, ws workspace.Workspace, id string, by api.Decider,
) (workspace.TaskRequest, error) {
	t, err := e.waitingOf(ctx, ws, id)
	if err != nil {
		return workspace.TaskRequest{}, err
	}

	if err := e.a.DecideTaskRequest(ctx, id, alloc.TaskDecision{From: workspace.TaskWaiting,
		To: workspace.TaskDiscarded, By: by.By, Client: by.Client, OwnHand: by.OwnHand}); err != nil {
		if errors.Is(err, alloc.ErrTaskRequestMoved) {
			return workspace.TaskRequest{}, refuseTaskNotWaiting
		}

		return workspace.TaskRequest{}, err
	}

	t.State, t.DecidedBy, t.DecidedByClient, t.DecidedOwnHand = workspace.TaskDiscarded, by.By, by.Client, by.OwnHand

	return t, nil
}
