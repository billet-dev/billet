package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/workspace"
)

// taskingWorkspaces is the backend with an owner's task for an agent, which records what it was
// given, and answers what a test sets.
type taskingWorkspaces struct {
	*startingWorkspaces

	tmu   sync.Mutex
	given []api.Task
}

func (s *taskingWorkspaces) GiveTask(_ context.Context, ws workspace.Workspace, task api.Task) (string, error) {
	s.tmu.Lock()
	defer s.tmu.Unlock()

	s.given = append(s.given, task)

	return s.answer, s.err
}

func (s *taskingWorkspaces) givenOf() []api.Task {
	s.tmu.Lock()
	defer s.tmu.Unlock()

	return append([]api.Task(nil), s.given...)
}

// AN OWNER'S TASK IS THE OWNER'S ALONE, HELD TO A SCHEDULE'S BOUNDS (#1623): the owner's running
// workspace is given it, in auto unless another settable mode is named, interrupting only where
// asked; a collaborator is refused, as a viewer and a stranger are as an agent's start refuses
// them; a task that is no task is refused before anybody is proved or asked. Accepted is 202,
// naming the identity its guest gave its start and the mode it runs in.
func TestAnOwnersTaskIsTheOwnersAlone(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		backend *fakeWorkspaces
		as      string
		body    string
		want    int
		given   *api.Task
		says    string
	}{
		"the owner": {backend: backend(), as: "octocat", body: `{"prompt":"Fix it."}`, want: http.StatusAccepted,
			given: &api.Task{Prompt: "Fix it.", Mode: "auto"}},
		"the owner, interrupting in a mode": {backend: backend(), as: "octocat",
			body: `{"prompt":"Fix it.","permission_mode":"acceptEdits","interrupt":true}`, want: http.StatusAccepted,
			given: &api.Task{Prompt: "Fix it.", Mode: "acceptEdits", Interrupt: true}},
		"a collaborator": {backend: sharedBackend(workspace.RoleCollaborator), as: "hubot",
			body: `{"prompt":"Fix it."}`, want: http.StatusForbidden, says: "only a workspace's owner"},
		"a viewer": {backend: sharedBackend(workspace.RoleViewer), as: "hubot", body: `{"prompt":"Fix it."}`,
			want: http.StatusForbidden},
		"a stranger": {backend: sharedBackend(workspace.RoleCollaborator), as: "monalisa",
			body: `{"prompt":"Fix it."}`, want: http.StatusNotFound},
		"no prompt": {backend: backend(), as: "octocat", body: `{"permission_mode":"auto"}`,
			want: http.StatusBadRequest, says: "a prompt is required"},
		"a prompt past its bound": {backend: backend(), as: "octocat",
			body: `{"prompt":"` + strings.Repeat("x", 8<<10+1) + `"}`, want: http.StatusBadRequest, says: "at most"},
		"the agent's default": {backend: backend(), as: "octocat",
			body: `{"prompt":"Fix it.","permission_mode":"default"}`, want: http.StatusBadRequest,
			says: "auto, acceptEdits or bypassPermissions"},
		"a body naming another": {backend: backend(), as: "octocat", body: `{"prompt":"Fix it.","restart":true}`,
			want: http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ws := &taskingWorkspaces{startingWorkspaces: &startingWorkspaces{fakeWorkspaces: tc.backend,
				answer: startRequest}}
			a := workspacesAPI(t, ws)

			grant := map[string]func(*testing.T) *webauth.Grant{"octocat": theOwner, "hubot": hubot,
				"monalisa": monalisa}[tc.as](t)

			code, body := send(t, a, grant, http.MethodPost, "/api/v1/workspaces/{id}/agent/task",
				"/api/v1/workspaces/"+wsID(1)+"/agent/task", tc.body)
			if code != tc.want || !strings.Contains(string(body), tc.says) {
				t.Fatalf("answered %d, want %d saying %q: %s", code, tc.want, tc.says, body)
			}

			given := ws.givenOf()

			if tc.given == nil {
				ws.mu.Lock()
				proved := append([]string(nil), ws.proved...)
				ws.mu.Unlock()

				// REFUSED BEFORE ANY OWNER IS PROVED OR ANY GUEST ASKED.
				if len(given) != 0 || len(proved) != 0 {
					t.Fatalf("a refused task proved %v and gave %v", proved, given)
				}

				return
			}

			if len(given) != 1 || given[0] != *tc.given {
				t.Fatalf("the backend was given %+v, want %+v", given, *tc.given)
			}

			var got api.GiveTaskResponse
			if err := json.Unmarshal(body, &got); err != nil || got.Workspace != wsID(1) ||
				got.Request != startRequest || string(got.PermissionMode) != string(tc.given.Mode) ||
				got.Interrupt != tc.given.Interrupt {
				t.Fatalf("answered %+v (%v)", got, err)
			}
		})
	}
}

// A BACKEND THAT GIVES NO TASK SAYS SO, and what one refuses is answered in its words.
func TestAnOwnersTaskIsAnsweredAsItsBackendSays(t *testing.T) {
	t.Parallel()

	working := &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict, Message: "says it is working"}

	for name, tc := range map[string]struct {
		ws   api.Workspaces
		want int
		says string
	}{
		"refused": {ws: &taskingWorkspaces{startingWorkspaces: &startingWorkspaces{fakeWorkspaces: backend(),
			err: working}}, want: http.StatusConflict, says: "says it is working"},
		"no tasks":  {ws: &startingWorkspaces{fakeWorkspaces: backend()}, want: http.StatusNotImplemented, says: "gives no"},
		"no starts": {ws: backend(), want: http.StatusNotImplemented, says: "gives no"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			code, body := send(t, workspacesAPI(t, tc.ws), theOwner(t), http.MethodPost,
				"/api/v1/workspaces/{id}/agent/task", "/api/v1/workspaces/"+wsID(1)+"/agent/task",
				`{"prompt":"Fix it."}`)
			if code != tc.want || !strings.Contains(string(body), tc.says) {
				t.Fatalf("answered %d, want %d saying %q: %s", code, tc.want, tc.says, body)
			}
		})
	}
}
