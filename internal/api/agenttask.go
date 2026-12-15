package api

import (
	"context"
	"net/http"
	"time"

	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/workspace"
)

// A TASK FOR A RUNNING WORKSPACE'S AGENT (#1623): its owner asks its agent's conversation a task
// next, in a permission mode a schedule may be saved in, the session ended and its conversation
// resumed with the task. It is its owner's alone, never a collaborator's, since its agent runs
// it on the owner's credentials; it is authorised as an agent's start is (the owner proved again
// by GitHub's ids now, and anyone else answered as a workspace that does not exist), refused while
// the agent says it is working unless the owner interrupts it, and refused while a scheduled run
// holds the workspace, whose end is decided from that agent. Accepted is 202, and what became of
// its start is the agent's state's to show.

// GiveTaskRequest and GiveTaskResponse are the route's bodies, apiwire's.
type (
	GiveTaskRequest  = apiwire.GiveTaskRequest
	GiveTaskResponse = apiwire.GiveTaskResponse
)

// Task is a task the API took: its prompt, held to a schedule's bounds, and the mode it runs in,
// always named.
type Task struct {
	Prompt    string
	Mode      schedule.PermissionMode
	Interrupt bool
}

// AgentTasker is a backend that gives a running workspace's agent its owner's task: GiveTask asks
// the guest, once, the owner proved already (AgentStarter.ProveAgentStart), answering the identity
// it accepted the task's start under. Each error is a *Refusal it worded, or anything else, which
// is could-not-tell. A backend without it gives no task.
type AgentTasker interface {
	GiveTask(ctx context.Context, ws workspace.Workspace, task Task) (string, error)
}

// refuseNoTask is a control plane whose backend gives no task.
var refuseNoTask = &Refusal{http.StatusNotImplemented, CodeNotOffered,
	"this control plane gives no workspace's agent a task"}

// refuseTaskNotOwner is a collaborator's task: the owner's alone.
var refuseTaskNotOwner = &Refusal{http.StatusForbidden, CodeForbidden,
	"only a workspace's owner gives its agent a task, since it runs on the owner's credentials"}

// checkTask is req as a task, or why it is refused: a prompt held to a schedule's bounds, and a
// mode a schedule may be saved in, auto when none is named.
func checkTask(req GiveTaskRequest) (Task, *Refusal) {
	if err := schedule.CheckPrompt(req.Prompt); err != nil {
		return Task{}, &Refusal{http.StatusBadRequest, CodeBadRequest, promptWords(err)}
	}

	mode := schedule.PermissionMode(req.PermissionMode)
	if mode == "" {
		mode = schedule.PermissionAuto
	}

	if !mode.Settable() {
		return Task{}, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"permission_mode is auto, acceptEdits or bypassPermissions"}
	}

	return Task{Prompt: req.Prompt, Mode: mode, Interrupt: req.Interrupt}, nil
}

// GiveTask gives the agent of workspace id the grant's person's task, as its start is authorised:
// their own alone, running, and its owner proved again. WHAT LET THE PERSON IN IS READ AGAIN ONCE
// THE OWNER IS PROVED, and the guest is asked only while it is what it was and the request and its
// grant still hold.
func (o *WorkspaceOps) GiveTask(ctx context.Context, g *webauth.Grant, id string, req GiveTaskRequest,
) (GiveTaskResponse, *Refusal) {
	if !g.OwnHand() {
		return GiveTaskResponse{}, refuseNotOwnHand
	}

	task, refused := checkTask(req)
	if refused != nil {
		return GiveTaskResponse{}, refused
	}

	a, refused := o.Attachable(ctx, g, id)
	if refused != nil {
		return GiveTaskResponse{}, refused
	}

	if !a.Owner() {
		return GiveTaskResponse{}, refuseTaskNotOwner
	}

	starter, ok := o.ws.(AgentStarter)
	tasker, tasks := o.ws.(AgentTasker)

	if !ok || !tasks {
		return GiveTaskResponse{}, refuseNoTask
	}

	proved := starter.ProveAgentStart(ctx, a.Workspace, false)

	again, refused := o.attachable(ctx, g, id, proveCached)
	if refused != nil {
		return GiveTaskResponse{}, refused
	}

	if again.Basis != a.Basis || again.Via != a.Via || again.Version != a.Version ||
		again.Workspace.CurrentCompute != a.Workspace.CurrentCompute || !again.Owner() {
		return GiveTaskResponse{}, refuseAccessMoved
	}

	if !stillAuthorised(ctx, g, time.Now()) {
		return GiveTaskResponse{}, afterRead(ctx, g, time.Now())
	}

	if proved != nil {
		return GiveTaskResponse{}, asRefusal(proved)
	}

	request, err := tasker.GiveTask(ctx, again.Workspace, task)
	if err != nil {
		return GiveTaskResponse{}, asRefusal(err)
	}

	return GiveTaskResponse{Workspace: a.Workspace.ID, Request: request, PermissionMode: apiwire.SettableMode(task.Mode),
		Interrupt: task.Interrupt}, nil
}

// giveTask is the route's handler: one JSON object, read as strictly as every other route's.
func (a *API) giveTask(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	var req GiveTaskRequest
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	given, refused := a.workspaces.GiveTask(r.Context(), g, r.PathValue("id"), req)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusAccepted, given)
}
