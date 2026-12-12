package mcp

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/workspace"
)

// taskBackend is the backend that records an MCP client's task, and would give one: it says what it
// recorded, and whether anything was ever given or confirmed.
type taskBackend struct {
	*backend

	tmu      sync.Mutex
	recorded []alloc.TaskAsk
	given    int
	// hosts is the host each create with a waiting task asked for.
	hosts []string
}

func (b *taskBackend) OpenTask(context.Context, workspace.Workspace) (workspace.TaskRequest, bool, error) {
	return workspace.TaskRequest{}, false, nil
}

func (b *taskBackend) AskTask(_ context.Context, ws workspace.Workspace, ask alloc.TaskAsk,
) (workspace.TaskRequest, error) {
	b.tmu.Lock()
	defer b.tmu.Unlock()

	b.recorded = append(b.recorded, ask)

	return workspace.TaskRequest{ID: strings.Repeat("ab", 16), WorkspaceID: ws.ID, Prompt: ask.Prompt,
		PermissionMode: string(ask.Mode), State: workspace.TaskWaiting, AskedAt: time.Unix(0, 0)}, nil
}

func (b *taskBackend) CreateAsked(_ context.Context, o api.WorkspaceOwner, repository, name, _, _, host, _ string,
	ask alloc.TaskAsk,
) (workspace.Workspace, error) {
	b.tmu.Lock()
	defer b.tmu.Unlock()

	b.recorded = append(b.recorded, ask)
	b.hosts = append(b.hosts, host)

	return workspace.Workspace{ID: strings.Repeat("c", 32), OwnerID: o.ID, Owner: o.Login, Repository: repository,
		Name: name, State: workspace.StateCreating}, nil
}

func (b *taskBackend) ConfirmTask(context.Context, workspace.Workspace, string, bool, api.Decider) (api.TaskConfirmed,
	error,
) {
	b.tmu.Lock()
	defer b.tmu.Unlock()

	b.given++

	return api.TaskConfirmed{}, nil
}

func (b *taskBackend) DiscardTask(context.Context, workspace.Workspace, string, api.Decider) (workspace.TaskRequest,
	error,
) {
	return workspace.TaskRequest{}, nil
}

func (b *taskBackend) GiveTask(context.Context, workspace.Workspace, api.Task) (string, error) {
	b.tmu.Lock()
	defer b.tmu.Unlock()

	b.given++

	return "", nil
}

// MCP RECORDS AN AGENT'S TASK, NEVER GIVES ONE (#1623): create_workspace's prompt and
// give_workspace_task's are recorded waiting for the owner, under the client's token, nothing given
// or confirmed; and a task in bypassPermissions is refused before anything is recorded.
func TestMCPRecordsATaskAndNeverGivesOne(t *testing.T) {
	t.Parallel()

	b := &taskBackend{backend: newBackend()}
	srv := edge(t, Handler(api.NewWorkspaceOps(b), api.NewScheduleOps(nil, time.Now), "test"),
		grants{"me": token(t, "1001")})
	cs := session(t, srv, "me", "", nil)

	if res := call(t, cs, "create_workspace", map[string]any{"repository": "acme/web", "name": "w",
		"prompt": "Fix the flaky test.", "host": "ubuntu-01"}); res.IsError {
		t.Fatalf("create_workspace with a prompt: %+v", res.Content)
	}

	if res := call(t, cs, "give_workspace_task", map[string]any{"id": mine,
		"prompt": "Then this.", "permission_mode": "acceptEdits"}); res.IsError {
		t.Fatalf("give_workspace_task: %+v", res.Content)
	}

	for _, tool := range []string{"create_workspace", "give_workspace_task"} {
		args := map[string]any{"repository": "acme/web", "name": "x", "id": mine,
			"prompt": "Do anything.", "permission_mode": "bypassPermissions"}
		if tool == "give_workspace_task" {
			delete(args, "repository")
			delete(args, "name")
		} else {
			delete(args, "id")
		}

		if res := call(t, cs, tool, args); !res.IsError {
			t.Errorf("%s in bypassPermissions was taken", tool)
		}
	}

	b.tmu.Lock()
	defer b.tmu.Unlock()

	if len(b.recorded) != 2 || b.recorded[0].Prompt != "Fix the flaky test." || b.recorded[1].Prompt != "Then this." ||
		b.recorded[1].Mode != "acceptEdits" || b.recorded[0].Token == "" {
		t.Errorf("recorded %+v", b.recorded)
	}

	if b.given != 0 {
		t.Errorf("MCP gave or confirmed %d tasks", b.given)
	}

	// THE HOST ASKED FOR (#519) reaches a create with a waiting task too.
	if len(b.hosts) != 1 || b.hosts[0] != "ubuntu-01" {
		t.Errorf("the waiting task's create was asked for hosts %v; want ubuntu-01", b.hosts)
	}
}
