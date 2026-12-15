package api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/workspace"
)

// A TASK AN MCP CLIENT ASKED, WAITING FOR ITS OWNER (#1623). A tool call may be an agent's own,
// reading what someone else wrote, so MCP only records a task (AskTask, CreateAsking), never asks
// it of an agent; the workspace's owner confirms it, or discards it, here, outside MCP, through a
// session or a token for the API, which MCP's token never is. A confirm names the task it confirms
// and carries out only its recorded words, so a client cannot change what the owner read; it is
// authorised as a task given directly is (GiveTask): the owner's alone, proved again by GitHub's
// ids.

// WaitingTask, ConfirmTaskRequest and ConfirmTaskResponse are apiwire's.
type (
	WaitingTask         = apiwire.WaitingTask
	ConfirmTaskRequest  = apiwire.ConfirmTaskRequest
	ConfirmTaskResponse = apiwire.ConfirmTaskResponse
)

// TaskRequests is a backend that records a task an MCP client asks, waiting for its workspace's
// owner, and carries out the owner's decision. Each error is a *Refusal it worded, or anything
// else, which is could-not-tell. A backend without it records no task.
type TaskRequests interface {
	// OpenTask is ws's task waiting or being delivered, false for none.
	OpenTask(ctx context.Context, ws workspace.Workspace) (workspace.TaskRequest, bool, error)
	// AskTask records ask for ws, waiting for its owner.
	AskTask(ctx context.Context, ws workspace.Workspace, ask alloc.TaskAsk) (workspace.TaskRequest, error)
	// CreateAsked creates a workspace as Workspaces.Create does, recording ask with it.
	CreateAsked(ctx context.Context, owner WorkspaceOwner, repository, name, golden, ref, host, size string,
		ask alloc.TaskAsk,
	) (workspace.Workspace, error)
	// ConfirmTask carries out ws's owner's confirmation of its waiting task id, the owner proved
	// already, by by: riding its first launch while that is unsent, else asking its running guest
	// once, interrupting what its agent works on where interrupt.
	ConfirmTask(ctx context.Context, ws workspace.Workspace, id string, interrupt bool, by Decider) (TaskConfirmed,
		error)
	// DiscardTask discards ws's waiting task id, by by, answering it discarded.
	DiscardTask(ctx context.Context, ws workspace.Workspace, id string, by Decider) (workspace.TaskRequest, error)
}

// TaskConfirmed is a confirmed task: riding its workspace's first launch, or accepted by its
// running guest under Request; Mode is the mode it runs in.
type TaskConfirmed struct {
	Rode    bool
	Request string
	Mode    string
}

var (
	refuseNoTaskRequests = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane records no task an MCP client asks"}
	refuseAskNotOwner = &Refusal{http.StatusForbidden, CodeForbidden,
		"a task is asked only of a workspace's owner, since its agent runs it on the owner's credentials"}
	refuseConfirmNotOwner = &Refusal{http.StatusForbidden, CodeForbidden,
		"only a workspace's owner confirms or discards a task for its agent"}
	refuseNoSuchTask = &Refusal{http.StatusNotFound, CodeNotFound, "no such task"}
)

// waitingTaskOf is t as a workspace's answer shows it.
func waitingTaskOf(t workspace.TaskRequest) *WaitingTask {
	return &WaitingTask{ID: t.ID, Prompt: t.Prompt, PermissionMode: apiwire.DecidedMode(t.PermissionMode), AskedBy: t.AskedByClient,
		AskedAt: t.AskedAt.UTC().Format(time.RFC3339), State: apiwire.TaskState(t.State)}
}

// waitingTaskFor is ws's open task for its owner's show, nil for none or a backend that records
// none, or why it could not be read.
func (o *WorkspaceOps) waitingTaskFor(ctx context.Context, ws workspace.Workspace) (*WaitingTask, *Refusal) {
	tr, ok := o.ws.(TaskRequests)
	if !ok {
		return nil, nil
	}

	// A WORKSPACE THAT ENDS OFFERS NO TASK TO DECIDE: none of its may be given any more.
	switch ws.State {
	case workspace.StateDestroying, workspace.StateDestroyed, workspace.StateFailed:
		return nil, nil
	}

	t, found, err := tr.OpenTask(ctx, ws)

	switch {
	case err != nil:
		return nil, refuseUnreadable
	case !found:
		return nil, nil
	}

	return waitingTaskOf(t), nil
}

// AskTask records a task an MCP client asks for the agent of workspace id, the grant's person's
// own, waiting for them: never asked of the agent from here. The prompt is held to a schedule's
// bounds and the mode to those a schedule may be saved in, auto when none is named.
func (o *WorkspaceOps) AskTask(ctx context.Context, g *webauth.Grant, id, prompt, mode string,
) (WaitingTask, *Refusal) {
	task, refused := checkTask(GiveTaskRequest{Prompt: prompt, PermissionMode: apiwire.SettableMode(mode)})
	if refused != nil {
		return WaitingTask{}, refused
	}

	a, refused := o.access(ctx, g, id, workspace.ActionView, proveCached)
	if refused != nil {
		return WaitingTask{}, refused
	}

	if !a.Owner() {
		return WaitingTask{}, refuseAskNotOwner
	}

	tr, ok := o.ws.(TaskRequests)
	if !ok {
		return WaitingTask{}, refuseNoTaskRequests
	}

	t, err := tr.AskTask(ctx, a.Workspace, alloc.TaskAsk{Prompt: task.Prompt, Mode: task.Mode,
		Token: g.Principal.TokenID})
	if err != nil {
		return WaitingTask{}, asRefusal(err)
	}

	return *waitingTaskOf(t), nil
}

// ConfirmTask confirms workspace id's waiting task taskID for the grant's person, its owner alone,
// proved again by GitHub's ids as a task given directly is: the workspace and the person's access
// are read again once the owner is proved, and the task is carried out only while they are what
// they were and the request and its grant still hold.
func (o *WorkspaceOps) ConfirmTask(ctx context.Context, g *webauth.Grant, id, taskID string, interrupt bool,
) (ConfirmTaskResponse, *Refusal) {
	if !g.OwnHand() {
		return ConfirmTaskResponse{}, refuseNotOwnHand
	}

	if workspace.CheckID(taskID) != nil {
		return ConfirmTaskResponse{}, refuseNoSuchTask
	}

	a, refused := o.access(ctx, g, id, workspace.ActionView, proveCached)
	if refused != nil {
		return ConfirmTaskResponse{}, refused
	}

	if !a.Owner() {
		return ConfirmTaskResponse{}, refuseConfirmNotOwner
	}

	tr, records := o.ws.(TaskRequests)
	starter, starts := o.ws.(AgentStarter)

	if !records || !starts {
		return ConfirmTaskResponse{}, refuseNoTaskRequests
	}

	proved := starter.ProveAgentStart(ctx, a.Workspace, false)

	again, refused := o.access(ctx, g, id, workspace.ActionView, proveCached)
	if refused != nil {
		return ConfirmTaskResponse{}, refused
	}

	if again.Basis != a.Basis || again.Version != a.Version || !again.Owner() ||
		again.Workspace.CurrentCompute != a.Workspace.CurrentCompute || again.Workspace.State != a.Workspace.State {
		return ConfirmTaskResponse{}, refuseAccessMoved
	}

	if !stillAuthorised(ctx, g, time.Now()) {
		return ConfirmTaskResponse{}, afterRead(ctx, g, time.Now())
	}

	if proved != nil {
		return ConfirmTaskResponse{}, asRefusal(proved)
	}

	c, err := tr.ConfirmTask(ctx, again.Workspace, taskID, interrupt, deciderOf(g))
	if err != nil {
		return ConfirmTaskResponse{}, asRefusal(err)
	}

	return ConfirmTaskResponse{Workspace: a.Workspace.ID, Task: taskID, Rode: c.Rode, Request: c.Request,
		PermissionMode: apiwire.SettableMode(c.Mode)}, nil
}

// DiscardTask discards workspace id's waiting task taskID for the grant's person, its owner alone,
// answering it discarded.
func (o *WorkspaceOps) DiscardTask(ctx context.Context, g *webauth.Grant, id, taskID string,
) (WaitingTask, *Refusal) {
	if workspace.CheckID(taskID) != nil {
		return WaitingTask{}, refuseNoSuchTask
	}

	a, refused := o.access(ctx, g, id, workspace.ActionView, proveCached)
	if refused != nil {
		return WaitingTask{}, refused
	}

	if !a.Owner() {
		return WaitingTask{}, refuseConfirmNotOwner
	}

	tr, ok := o.ws.(TaskRequests)
	if !ok {
		return WaitingTask{}, refuseNoTaskRequests
	}

	t, err := tr.DiscardTask(ctx, a.Workspace, taskID, deciderOf(g))
	if err != nil {
		return WaitingTask{}, asRefusal(err)
	}

	return *waitingTaskOf(t), nil
}

// confirmTask is the confirm route's handler: a body is optional, none at all confirming without
// an interrupt, and one given is one JSON object, read as strictly as every other route's.
func (a *API) confirmTask(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, "the body could not be read whole"})

		return
	}

	var req ConfirmTaskRequest

	if len(body) > 0 {
		if bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
			a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest,
				"the body is one JSON object, or none at all"})

			return
		}

		r.Body = io.NopCloser(bytes.NewReader(body))

		if refused := readBody(r, &req); refused != nil {
			a.writeRefusal(w, refused)

			return
		}
	}

	confirmed, refused := a.workspaces.ConfirmTask(r.Context(), g, r.PathValue("id"), r.PathValue("task"),
		req.Interrupt)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusAccepted, confirmed)
}

// discardTask is the discard route's handler.
func (a *API) discardTask(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	discarded, refused := a.workspaces.DiscardTask(r.Context(), g, r.PathValue("id"), r.PathValue("task"))
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, discarded)
}

// Decider is who decides a task request and through which grant (#1656): the person, as the
// grant names them, the client it acted through (webauth.Grant.Client) and whether it was their
// own hand, recorded with the decision; never anything a request says.
type Decider struct {
	By, Client string
	OwnHand    bool
}

// deciderOf is g as a task's decision records it.
func deciderOf(g *webauth.Grant) Decider {
	return Decider{By: g.Principal.Subject, Client: g.Client(), OwnHand: g.OwnHand()}
}

// refuseNotOwnHand is a task given, or confirmed, by anything but its owner's own hand
// (webauth.Grant.OwnHand, #1623): a client acting for a chat, whose words someone else may have
// written, never starts an agent's work on its own, even holding a token for the API.
var refuseNotOwnHand = &Refusal{Status: http.StatusForbidden, Code: CodeForbidden,
	Message: "a task is given to an agent, or confirmed, only by its workspace's owner's own hand: billet's app, " +
		"or billet ws signed in; another client records a task for the owner to confirm"}
