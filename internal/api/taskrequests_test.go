package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/workspace"
)

// askingWorkspaces is the backend that records a task an MCP client asks, waiting for its owner,
// and says what it was asked of each.
type askingWorkspaces struct {
	*taskingWorkspaces

	amu        sync.Mutex
	open       *workspace.TaskRequest
	asked      []alloc.TaskAsk
	createdFor []alloc.TaskAsk
	confirmed  []string
	discarded  []string
	deciders   []api.Decider
	confirm    api.TaskConfirmed
}

func (s *askingWorkspaces) OpenTask(context.Context, workspace.Workspace) (workspace.TaskRequest, bool, error) {
	s.amu.Lock()
	defer s.amu.Unlock()

	if s.open == nil {
		return workspace.TaskRequest{}, false, nil
	}

	return *s.open, true, nil
}

func (s *askingWorkspaces) AskTask(_ context.Context, ws workspace.Workspace, ask alloc.TaskAsk,
) (workspace.TaskRequest, error) {
	s.amu.Lock()
	defer s.amu.Unlock()

	s.asked = append(s.asked, ask)

	return workspace.TaskRequest{ID: strings.Repeat("ab", 16), WorkspaceID: ws.ID, Prompt: ask.Prompt,
		PermissionMode: string(ask.Mode), State: workspace.TaskWaiting, AskedAt: time.Unix(0, 0)}, nil
}

func (s *askingWorkspaces) CreateAsked(_ context.Context, o api.WorkspaceOwner, repository, name, _, _, _, _ string,
	ask alloc.TaskAsk,
) (workspace.Workspace, error) {
	s.amu.Lock()
	defer s.amu.Unlock()

	s.createdFor = append(s.createdFor, ask)

	return workspace.Workspace{ID: strings.Repeat("c", 32), OwnerID: o.ID, Owner: o.Login, Repository: repository,
		Name: name, State: workspace.StateCreating}, nil
}

func (s *askingWorkspaces) ConfirmTask(_ context.Context, ws workspace.Workspace, id string, interrupt bool,
	by api.Decider,
) (api.TaskConfirmed, error) {
	s.amu.Lock()
	defer s.amu.Unlock()

	s.confirmed = append(s.confirmed, ws.ID+" "+id+" "+by.By+map[bool]string{true: " interrupt", false: ""}[interrupt])
	s.deciders = append(s.deciders, by)

	return s.confirm, nil
}

func (s *askingWorkspaces) DiscardTask(_ context.Context, ws workspace.Workspace, id string, by api.Decider,
) (workspace.TaskRequest, error) {
	s.amu.Lock()
	defer s.amu.Unlock()

	s.discarded = append(s.discarded, ws.ID+" "+id+" "+by.By)
	s.deciders = append(s.deciders, by)

	// AS THE LEDGER DOES, a discarded task is answered with the mode it was asked in.
	return workspace.TaskRequest{ID: id, WorkspaceID: ws.ID, State: workspace.TaskDiscarded, PermissionMode: "auto"}, nil
}

func asking(b *fakeWorkspaces) *askingWorkspaces {
	return &askingWorkspaces{taskingWorkspaces: &taskingWorkspaces{startingWorkspaces: &startingWorkspaces{
		fakeWorkspaces: b, answer: startRequest}}, confirm: api.TaskConfirmed{Request: startRequest, Mode: "auto"}}
}

// AN MCP CLIENT'S TASK IS ITS WORKSPACE'S OWNER'S TO SEE, CONFIRM AND DISCARD (#1623): the owner's
// show carries it, a collaborator's nothing of it; the owner's confirm names the task and is asked of
// the backend with its interrupt, its owner proved first; a collaborator's confirm or discard is
// refused before anything is proved or asked; and a task named by no id is none.
func TestAnMCPClientsTaskIsItsOwnersToDecide(t *testing.T) {
	t.Parallel()

	task := strings.Repeat("ab", 16)
	waiting := &workspace.TaskRequest{ID: task, WorkspaceID: wsID(1), Prompt: "Fix it.", PermissionMode: "auto",
		AskedByClient: "Claude", State: workspace.TaskWaiting, AskedAt: time.Unix(0, 0)}

	t.Run("the owner's show", func(t *testing.T) {
		t.Parallel()

		ws := asking(backend())
		ws.open = waiting

		code, body := send(t, workspacesAPI(t, ws), theOwner(t), http.MethodGet, "/api/v1/workspaces/{id}",
			"/api/v1/workspaces/"+wsID(1), "")

		var got api.WorkspaceResponse
		if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil || got.WaitingTask == nil ||
			got.WaitingTask.ID != task || got.WaitingTask.AskedBy != "Claude" {
			t.Fatalf("answered %d: %s", code, body)
		}
	})

	t.Run("a collaborator's show", func(t *testing.T) {
		t.Parallel()

		ws := asking(sharedBackend(workspace.RoleCollaborator))
		ws.open = waiting

		code, body := send(t, workspacesAPI(t, ws), hubot(t), http.MethodGet, "/api/v1/workspaces/{id}",
			"/api/v1/workspaces/"+wsID(1), "")
		if code != http.StatusOK || strings.Contains(string(body), "waiting_task") ||
			strings.Contains(string(body), "Fix it.") {
			t.Fatalf("a collaborator was shown %d: %s", code, body)
		}
	})

	for name, tc := range map[string]struct {
		backend *fakeWorkspaces
		as      func(*testing.T) *webauth.Grant
		verb    string
		task    string
		body    string
		want    int
		asked   string
	}{
		"the owner confirms": {backend: backend(), as: theOwner, verb: "confirm", task: task, want: http.StatusAccepted,
			asked: wsID(1) + " " + task + " octocat"},
		"the owner confirms, interrupting": {backend: backend(), as: theOwner, verb: "confirm", task: task,
			body: `{"interrupt":true}`, want: http.StatusAccepted, asked: wsID(1) + " " + task + " octocat interrupt"},
		"the owner discards": {backend: backend(), as: theOwner, verb: "discard", task: task, want: http.StatusOK,
			asked: wsID(1) + " " + task + " octocat"},
		"a collaborator confirms": {backend: sharedBackend(workspace.RoleCollaborator), as: hubot, verb: "confirm",
			task: task, want: http.StatusForbidden},
		"a collaborator discards": {backend: sharedBackend(workspace.RoleCollaborator), as: hubot, verb: "discard",
			task: task, want: http.StatusForbidden},
		"a stranger": {backend: sharedBackend(workspace.RoleCollaborator), as: monalisa, verb: "confirm", task: task,
			want: http.StatusNotFound},
		"no task's id": {backend: backend(), as: theOwner, verb: "confirm", task: "not-one", want: http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ws := asking(tc.backend)
			code, body := send(t, workspacesAPI(t, ws), tc.as(t), http.MethodPost,
				"/api/v1/workspaces/{id}/tasks/{task}/"+tc.verb,
				"/api/v1/workspaces/"+wsID(1)+"/tasks/"+tc.task+"/"+tc.verb, tc.body)
			if code != tc.want {
				t.Fatalf("answered %d, want %d: %s", code, tc.want, body)
			}

			ws.amu.Lock()
			decided := append(append([]string(nil), ws.confirmed...), ws.discarded...)
			ws.amu.Unlock()

			ws.mu.Lock()
			proved := append([]string(nil), ws.proved...)
			ws.mu.Unlock()

			switch {
			case tc.asked == "" && (len(decided) != 0 || len(proved) != 0):
				t.Errorf("a refused %s asked %v and proved %v", tc.verb, decided, proved)
			case tc.asked != "" && (len(decided) != 1 || decided[0] != tc.asked):
				t.Errorf("the backend was asked %v, want %q", decided, tc.asked)
			case tc.verb == "confirm" && tc.asked != "" && len(proved) != 1:
				t.Errorf("a confirm proved %v, want its owner once", proved)
			}
		})
	}
}

// MCP RECORDS, NEVER GIVES (#1623): its create's prompt is recorded with the workspace, waiting for
// the owner, under the grant's token, and no create carrying a task is asked; and MCP's ask of
// another's workspace is refused, its own recorded waiting.
func TestMCPsTaskIsRecordedNeverGiven(t *testing.T) {
	t.Parallel()

	ws := asking(backend())
	ops := workspacesAPI(t, ws).Workspaces()

	mcpGrant := person(t, "mcp-token-1", webauth.ScopeWorkspaces)

	if _, refused := ops.CreateAsking(t.Context(), mcpGrant, api.CreateWorkspaceRequest{Repository: "acme/api",
		Name: "w", Prompt: "Fix it."}); refused != nil {
		t.Fatalf("an MCP create with a prompt: %+v", refused)
	}

	ws.amu.Lock()
	createdFor := append([]alloc.TaskAsk(nil), ws.createdFor...)
	ws.amu.Unlock()

	if len(createdFor) != 1 || createdFor[0].Prompt != "Fix it." || createdFor[0].Token != "mcp-token-1" ||
		createdFor[0].Mode != "auto" {
		t.Fatalf("the create recorded %+v", createdFor)
	}

	ws.mu.Lock()
	given := append([]string(nil), ws.created...)
	ws.mu.Unlock()

	if len(given) != 0 {
		t.Errorf("an MCP create gave its agent a task: %v", given)
	}

	if _, refused := ops.AskTask(t.Context(), mcpGrant, wsID(2), "Fix theirs.", ""); refused == nil {
		t.Error("an ask of another's workspace was recorded")
	}

	if w, refused := ops.AskTask(t.Context(), mcpGrant, wsID(1), "Fix it.", ""); refused != nil ||
		w.State != "waiting" {
		t.Errorf("an ask of the owner's own workspace: %+v %+v", w, refused)
	}
}
