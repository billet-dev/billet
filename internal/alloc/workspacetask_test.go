package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/schedule"
)

// A CREATE'S TASK IS WRITTEN WITH ITS WORKSPACE, IN ITS TRANSACTION, IN AN EXPLICIT MODE (#519):
// the first launch reads it as a scheduled run's (WorkspaceTask), and a create with none
// leaves none.
func TestACreatesTaskIsWrittenWithItsWorkspace(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	req := CreateRequest{Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919,
		RepositoryID: 7777, Repository: "acme/test", Name: "tasked", GoldenID: g.ID, CreatedBy: "test",
		Task: &Task{Prompt: "Fix the flaky test.", Mode: schedule.PermissionAcceptEdits}}

	ws, _, err := a.CreateWorkspace(t.Context(), req)
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}

	prompt, mode, found, err := a.WorkspaceTask(t.Context(), ws.ID)
	if err != nil || !found || prompt != "Fix the flaky test." || mode != schedule.PermissionAcceptEdits {
		t.Fatalf("the task: %q %q found %t, %v", prompt, mode, found, err)
	}

	plain, _ := createWorkspace(t, a, g, "plain")
	if _, _, found, err := a.WorkspaceTask(t.Context(), plain.ID); err != nil || found {
		t.Errorf("a create with no task has one: found %t, %v", found, err)
	}
}

// A TASK THE PLANE MAY NOT RUN IS REFUSED BEFORE ANYTHING IS WRITTEN: one beside a resumed
// conversation, which was asked before; one outside a schedule's bounds; one in a mode a
// schedule may not be saved in, the agent's default among them.
func TestATaskThePlaneMayNotRunIsRefused(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	for name, edit := range map[string]func(*CreateRequest){
		"beside a resume": func(r *CreateRequest) {
			r.Conversation, r.ConversationResumed, r.ResumeHome = "11111111-2222-4333-8444-555555555555", true,
				"cephfs:homes/acme"
		},
		"empty":            func(r *CreateRequest) { r.Task.Prompt = "  " },
		"too long":         func(r *CreateRequest) { r.Task.Prompt = strings.Repeat("x", schedule.MaxPrompt+1) },
		"the default mode": func(r *CreateRequest) { r.Task.Mode = schedule.PermissionDefault },
		"no mode":          func(r *CreateRequest) { r.Task.Mode = "" },
	} {
		t.Run(name, func(t *testing.T) {
			req := CreateRequest{Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919,
				RepositoryID: 7777, Repository: "acme/test", Name: "refused", GoldenID: g.ID, CreatedBy: "test",
				Task: &Task{Prompt: "Fix it.", Mode: schedule.PermissionAuto}}
			edit(&req)

			_, _, err := a.CreateWorkspace(t.Context(), req)
			if !errors.Is(err, ErrWorkspaceRefused) {
				t.Fatalf("CreateWorkspace: %v, want it refused", err)
			}

			open, err := a.OpenWorkspaces(t.Context())
			if err != nil {
				t.Fatal(err)
			}

			for _, w := range open {
				if w.Name == "refused" {
					t.Error("a refused create wrote its workspace")
				}
			}
		})
	}
}
