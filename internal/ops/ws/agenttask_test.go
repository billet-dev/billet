package ws

import (
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api/apiwire"
)

// `billet ws agent task` GIVES ITS TASK WHOLE AND SAYS WHAT BECAME OF ITS START (#1623): the
// prompt, the mode named and whether it interrupts reach the edge; a start that stayed up succeeds
// and says a crash is not continued; an answer naming another workspace or another ask is not this
// one's; and a task given empty, or none, is refused before the edge is asked.
func TestAgentTaskGivesItsTaskAndFollowsIt(t *testing.T) {
	t.Parallel()

	id := strings.Repeat("1", 32)
	request := strings.Repeat("5e", 16)
	up := &apiwire.AgentState{Read: apiwire.AgentRead, Session: "up", State: "none", StartRequest: request,
		StartOutcome: apiwire.AgentStartStarted}

	for name, tc := range map[string]struct {
		args   []string
		answer apiwire.GiveTaskResponse
		sent   *apiwire.GiveTaskRequest
		ok     bool
		says   string
	}{
		"a task": {args: []string{"agent", "task", id, "--prompt", "Fix the flaky test."},
			answer: apiwire.GiveTaskResponse{Workspace: id, Request: request, PermissionMode: "auto"},
			sent:   &apiwire.GiveTaskRequest{Prompt: "Fix the flaky test."}, ok: true, says: "is not told to go on"},
		"interrupting, in a mode": {args: []string{"agent", "task", id, "--prompt", "Fix it.", "--permission-mode",
			"acceptEdits", "--interrupt"}, answer: apiwire.GiveTaskResponse{Workspace: id, Request: request,
			PermissionMode: "acceptEdits", Interrupt: true}, sent: &apiwire.GiveTaskRequest{Prompt: "Fix it.",
			PermissionMode: "acceptEdits", Interrupt: true}, ok: true, says: "in acceptEdits"},
		"another workspace's": {args: []string{"agent", "task", id, "--prompt", "Fix it."},
			answer: apiwire.GiveTaskResponse{Workspace: strings.Repeat("2", 32), Request: request},
			sent:   &apiwire.GiveTaskRequest{Prompt: "Fix it."}, says: "whether it was given is not known"},
		"another mode's": {args: []string{"agent", "task", id, "--prompt", "Fix it."},
			answer: apiwire.GiveTaskResponse{Workspace: id, Request: request, PermissionMode: "bypassPermissions"},
			sent:   &apiwire.GiveTaskRequest{Prompt: "Fix it."}, says: "whether it was given is not known"},
		"another ask's": {args: []string{"agent", "task", id, "--prompt", "Fix it.", "--interrupt"},
			answer: apiwire.GiveTaskResponse{Workspace: id, Request: request, PermissionMode: "auto"},
			sent:   &apiwire.GiveTaskRequest{Prompt: "Fix it.", Interrupt: true}, says: "whether it was given is not known"},
		"no task":            {args: []string{"agent", "task", id}, says: "usage: billet ws agent task"},
		"a task given empty": {args: []string{"agent", "task", id, "--prompt", ""}, says: "given empty"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			e := newFakeEdge(t)
			e.taskAnswer, e.readAgent = tc.answer, up

			out := &syncBuffer{}
			env := testEnv(t, out, nil)

			if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
				AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
				t.Fatal(err)
			}

			err := Run(t.Context(), env, tc.args)

			said := out.String()
			if err != nil {
				said += err.Error()
			}

			if (err == nil) != tc.ok || !strings.Contains(said, tc.says) {
				t.Fatalf("answered %v, said %q; want ok %t, saying %q", err, out.String(), tc.ok, tc.says)
			}

			e.mu.Lock()
			sent, tasks := e.tasked, e.tasks
			e.mu.Unlock()

			switch {
			case tc.sent == nil && tasks != 0:
				t.Errorf("a refused task asked the edge %d times", tasks)
			case tc.sent != nil && (tasks != 1 || sent != *tc.sent):
				t.Errorf("the edge was sent %+v %d times, want %+v once", sent, tasks, *tc.sent)
			}
		})
	}
}
