package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/schedule"
)

// newTaskAllocator is newWorkspaceAllocator with its host registered at wire, its golden
// published.
func newTaskAllocator(t *testing.T, wire int) (*Allocator, string) {
	t.Helper()

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB},
		[]config.Tier{tier("small", 2, 4*config.GiB)})

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = wire, wire
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces = true

	epoch, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	return a, publishedGolden(t, a, epoch).ID
}

// taskCreate is a create of acme/test's workspace name from golden asking task.
func taskCreate(golden, name string, task *Task) CreateRequest {
	return CreateRequest{Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919,
		RepositoryID: 7777, Repository: "acme/test", Name: name, GoldenID: golden, CreatedBy: "test", Task: task}
}

// A CREATE'S TASK IS WRITTEN WITH ITS WORKSPACE, IN ITS TRANSACTION, IN AN EXPLICIT MODE (#519):
// the first launch reads it as a scheduled run's (WorkspaceTask), and a create with none
// leaves none.
func TestACreatesTaskIsWrittenWithItsWorkspace(t *testing.T) {
	t.Parallel()

	a, golden := newTaskAllocator(t, TaskWireVersion)

	ws, _, err := a.CreateWorkspace(t.Context(), taskCreate(golden, "tasked",
		&Task{Prompt: "Fix the flaky test.", Mode: schedule.PermissionAcceptEdits}))
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}

	prompt, mode, found, err := a.WorkspaceTask(t.Context(), ws.ID)
	if err != nil || !found || prompt != "Fix the flaky test." || mode != schedule.PermissionAcceptEdits {
		t.Fatalf("the task: %q %q found %t, %v", prompt, mode, found, err)
	}

	plain, _, err := a.CreateWorkspace(t.Context(), taskCreate(golden, "plain", nil))
	if err != nil {
		t.Fatalf("CreateWorkspace with no task: %v", err)
	}

	if _, _, found, err := a.WorkspaceTask(t.Context(), plain.ID); err != nil || found {
		t.Errorf("a create with no task has one: found %t, %v", found, err)
	}
}

// A TASK IS PLACED ONLY WHERE ITS LAUNCH CAN CARRY IT, whatever floor its caller set (#519): on
// a deployment whose host is at the workspace wire, a create with a task and no MinWire of its
// own finds room only on a host too old, and one with none is placed.
func TestTheAllocatorHoldsATaskToItsWire(t *testing.T) {
	t.Parallel()

	a, golden := newTaskAllocator(t, WorkspaceWireVersion)

	_, _, err := a.CreateWorkspace(t.Context(), taskCreate(golden, "tasked",
		&Task{Prompt: "Fix it.", Mode: schedule.PermissionAuto}))
	if !errors.Is(err, ErrNodeTooOld) || !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a task with room only on a host at wire %d: %v, want ErrNodeTooOld", WorkspaceWireVersion, err)
	}

	if _, _, err := a.CreateWorkspace(t.Context(), taskCreate(golden, "plain", nil)); err != nil {
		t.Errorf("a create with no task on that host: %v", err)
	}
}

// A TASK THE PLANE MAY NOT RUN IS REFUSED BEFORE ANYTHING IS WRITTEN, saying why: one beside a
// resumed conversation, which was asked before; one outside a schedule's bounds; one in a mode
// a schedule may not be saved in, the agent's default among them.
func TestATaskThePlaneMayNotRunIsRefused(t *testing.T) {
	t.Parallel()

	a, golden := newTaskAllocator(t, TaskWireVersion)

	for name, tc := range map[string]struct {
		edit  func(*CreateRequest)
		words string
	}{
		"beside a resume": {func(r *CreateRequest) {
			r.Conversation, r.ConversationResumed, r.ResumeHome = "11111111-2222-4333-8444-555555555555", true,
				"cephfs:homes/acme"
		}, "never one resumed"},
		"empty":            {func(r *CreateRequest) { r.Task.Prompt = "  " }, "prompt is required"},
		"too long":         {func(r *CreateRequest) { r.Task.Prompt = strings.Repeat("x", schedule.MaxPrompt+1) }, "at most"},
		"the default mode": {func(r *CreateRequest) { r.Task.Mode = schedule.PermissionDefault }, "permission mode"},
		"no mode":          {func(r *CreateRequest) { r.Task.Mode = "" }, "permission mode"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			req := taskCreate(golden, "refused", &Task{Prompt: "Fix it.", Mode: schedule.PermissionAuto})
			tc.edit(&req)

			_, _, err := a.CreateWorkspace(t.Context(), req)
			if !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), tc.words) ||
				strings.Contains(err.Error(), "schedule:") {
				t.Fatalf("CreateWorkspace: %v, want it refused saying %q", err, tc.words)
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
