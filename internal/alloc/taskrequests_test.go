package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/workspace"
)

func anAsk(workspaceID string) TaskAsk {
	return TaskAsk{WorkspaceID: workspaceID, Prompt: "Fix the flaky test.", Mode: schedule.PermissionAuto,
		Client: "Claude\x07 Desktop", Token: strings.Repeat("7", 32)}
}

// AN MCP CLIENT'S TASK IS RECORDED WAITING FOR ITS OWNER, ONE OPEN A WORKSPACE (#1623): its words,
// its client's name cleaned of what does not print, and its token; a second ask while one is open is
// refused, as is a mode a schedule may not be saved in, and an ask of a workspace that ended.
func TestAnMCPClientsTaskWaitsForItsOwner(t *testing.T) {
	t.Parallel()

	a, golden := newTaskAllocator(t, TaskWireVersion)
	ws, _, err := a.CreateWorkspace(t.Context(), taskCreate(golden, "w", nil))
	if err != nil {
		t.Fatal(err)
	}

	got, err := a.RecordTaskRequest(t.Context(), anAsk(ws.ID))
	if err != nil || got.State != workspace.TaskWaiting || got.AskedByClient != "Claude Desktop" ||
		got.Prompt != "Fix the flaky test." || got.PermissionMode != "auto" || got.AskedAt.IsZero() {
		t.Fatalf("recorded %+v (%v)", got, err)
	}

	open, found, err := a.OpenTaskRequest(t.Context(), ws.ID)
	if err != nil || !found || open.ID != got.ID {
		t.Fatalf("the open task is %+v, found %t (%v)", open, found, err)
	}

	if _, err := a.RecordTaskRequest(t.Context(), anAsk(ws.ID)); !errors.Is(err, ErrTaskRequestOpen) {
		t.Errorf("a second ask while one is open: %v, want ErrTaskRequestOpen", err)
	}

	defaulted := anAsk(ws.ID)
	defaulted.Mode = schedule.PermissionDefault

	if _, err := a.RecordTaskRequest(t.Context(), defaulted); !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("an ask in the agent's default mode: %v, want refused", err)
	}

	if _, err := a.RecordTaskRequest(t.Context(), anAsk(strings.Repeat("0", 32))); !errors.Is(err,
		ErrWorkspaceNotFound) {
		t.Errorf("an ask of no workspace: %v, want ErrWorkspaceNotFound", err)
	}

	// AN ASK IS A CLIENT'S, which never names bypassPermissions, whatever transport carried it.
	bypass := anAsk(ws.ID)
	bypass.Mode = schedule.PermissionBypass

	if _, err := a.RecordTaskRequest(t.Context(), bypass); !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("an ask in bypassPermissions: %v, want refused", err)
	}

	// A WORKSPACE THAT ENDS TAKES NO ASK.
	other, _, err := a.CreateWorkspace(t.Context(), taskCreate(golden, "ending", nil))
	if err != nil {
		t.Fatal(err)
	}

	if err := a.RequestWorkspace(t.Context(), other.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatal(err)
	}

	if err := a.BeginDestroy(t.Context(), other.ID, wsOf(t, a, other.ID).Epoch); err != nil {
		t.Fatal(err)
	}

	if _, err := a.RecordTaskRequest(t.Context(), anAsk(other.ID)); !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("an ask of a workspace being destroyed: %v, want refused", err)
	}
}

// A REQUEST MOVES ONLY FROM THE STATE IT WAS READ IN, and once it is no longer open another may be
// asked: a discard of the waiting one holds, a second from waiting is refused as moved.
func TestATaskRequestMovesOnlyFromWhereItWasRead(t *testing.T) {
	t.Parallel()

	a, golden := newTaskAllocator(t, TaskWireVersion)
	ws, _, err := a.CreateWorkspace(t.Context(), taskCreate(golden, "w", nil))
	if err != nil {
		t.Fatal(err)
	}

	req, err := a.RecordTaskRequest(t.Context(), anAsk(ws.ID))
	if err != nil {
		t.Fatal(err)
	}

	discard := TaskDecision{From: workspace.TaskWaiting, To: workspace.TaskDiscarded, By: "octocat"}
	if err := a.DecideTaskRequest(t.Context(), req.ID, discard); err != nil {
		t.Fatalf("discard: %v", err)
	}

	if err := a.DecideTaskRequest(t.Context(), req.ID, discard); !errors.Is(err, ErrTaskRequestMoved) {
		t.Errorf("a second discard: %v, want ErrTaskRequestMoved", err)
	}

	got, err := a.TaskRequest(t.Context(), req.ID)
	if err != nil || got.State != workspace.TaskDiscarded || got.DecidedBy != "octocat" || got.DecidedAt.IsZero() {
		t.Errorf("the discarded request reads %+v (%v)", got, err)
	}

	if _, found, err := a.OpenTaskRequest(t.Context(), ws.ID); err != nil || found {
		t.Errorf("a discarded request is still open: found %t (%v)", found, err)
	}

	if _, err := a.RecordTaskRequest(t.Context(), anAsk(ws.ID)); err != nil {
		t.Errorf("a new ask once none is open: %v", err)
	}
}

// A CONFIRM RIDES A CREATING WORKSPACE'S FIRST LAUNCH ONLY WHILE THAT LAUNCH IS UNSENT, ON A HOST AT
// THE TASK'S WIRE: written into workspace_tasks, the compute's epoch moved so a dispatch that read no
// task is fenced, and the request delivered. A host below the wire, or a launch already claimed,
// writes nothing and leaves the request waiting.
func TestAConfirmRidesAnUnsentFirstLaunchAlone(t *testing.T) {
	t.Parallel()

	t.Run("unsent, on a host at the wire", func(t *testing.T) {
		t.Parallel()

		a, golden := newTaskAllocator(t, TaskWireVersion)
		ws, cmp, err := a.CreateWorkspace(t.Context(), taskCreate(golden, "w", nil))
		if err != nil {
			t.Fatal(err)
		}

		req, err := a.RecordTaskRequest(t.Context(), anAsk(ws.ID))
		if err != nil {
			t.Fatal(err)
		}

		if err := a.RideTaskRequest(t.Context(), req.ID, "octocat", "billet-cli", true); err != nil {
			t.Fatalf("ride: %v", err)
		}

		prompt, mode, found, err := a.WorkspaceTask(t.Context(), ws.ID)
		if err != nil || !found || prompt != req.Prompt || mode != schedule.PermissionAuto {
			t.Errorf("the launch's task is %q %q found %t (%v)", prompt, mode, found, err)
		}

		after, err := a.WorkspaceCompute(t.Context(), cmp.ID)
		if err != nil || after.Epoch == cmp.Epoch {
			t.Errorf("the compute's epoch is %d, was %d (%v): a dispatch that read no task is not fenced",
				after.Epoch, cmp.Epoch, err)
		}

		if got, err := a.TaskRequest(t.Context(), req.ID); err != nil || got.State != workspace.TaskDelivered {
			t.Errorf("the request is %+v (%v), want delivered", got, err)
		}
	})

	for name, setup := range map[string]func(t *testing.T) (*Allocator, string){
		"a host below the wire": func(t *testing.T) (*Allocator, string) {
			t.Helper()

			a, golden := newTaskAllocator(t, WorkspaceWireVersion)
			ws, _, err := a.CreateWorkspace(t.Context(), taskCreate(golden, "w", nil))
			if err != nil {
				t.Fatal(err)
			}

			return a, ws.ID
		},
		// A FORK'S START IS A FORK, WHICH CARRIES NO TASK: a task ridden into it would be
		// recorded delivered and never asked.
		"a fork": func(t *testing.T) (*Allocator, string) {
			t.Helper()

			a, epoch := newWorkspaceAllocator(t)
			g := publishedGolden(t, a, epoch)
			source, _ := runningWorkspace(t, a, g, "source")

			reg := testRegistration(wsHost, config.ProviderFirecracker)
			reg.VCPU, reg.Memory = 8, 16*config.GiB
			wire := max(ForksWireVersion, WorkspaceWireVersion, TaskWireVersion)
			reg.WireMax, reg.WireVersion = wire, wire
			reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
			reg.ForksWorkspaces = true

			next, err := a.RegisterNode(t.Context(), reg)
			if err != nil {
				t.Fatal(err)
			}

			if err := a.RecordNodeFingerprint(t.Context(), wsHost, next, wsImage, wsFingerprint); err != nil {
				t.Fatal(err)
			}

			fork, _, _, err := a.ForkWorkspace(t.Context(), source.ID, "forked", "", "test", 0, octocatOnTest)
			if err != nil {
				t.Fatal(err)
			}

			return a, fork.ID
		},
		// A RECOVERY'S START CARRIES NO TASK (#1688): one confirmed while it is being recovered waits.
		"a recovery's start": func(t *testing.T) (*Allocator, string) {
			t.Helper()

			a, golden := newTaskAllocator(t, TaskWireVersion)
			ws, cmp, err := a.CreateWorkspace(t.Context(), taskCreate(golden, "w", nil))
			if err != nil {
				t.Fatal(err)
			}

			if err := a.MarkComputeGone(t.Context(), cmp.ID, cmp.Epoch, workspace.ProofInventoryAbsent, ""); err != nil {
				t.Fatal(err)
			}

			if err := a.RequestRecover(t.Context(), ws.ID, "octocat"); err != nil {
				t.Fatal(err)
			}

			asked, err := a.Workspace(t.Context(), ws.ID)
			if err != nil {
				t.Fatal(err)
			}

			if _, err := a.BeginRecover(t.Context(), ws.ID, asked.Epoch, golden, "", false); err != nil {
				t.Fatal(err)
			}

			return a, ws.ID
		},
		"a launch already claimed": func(t *testing.T) (*Allocator, string) {
			t.Helper()

			a, golden := newTaskAllocator(t, TaskWireVersion)
			ws, cmp, err := a.CreateWorkspace(t.Context(), taskCreate(golden, "w", nil))
			if err != nil {
				t.Fatal(err)
			}

			if _, err := a.MarkComputeLaunching(t.Context(), cmp.ID, cmp.Epoch, wsHolder); err != nil {
				t.Fatal(err)
			}

			return a, ws.ID
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a, wsID := setup(t)

			req, err := a.RecordTaskRequest(t.Context(), anAsk(wsID))
			if err != nil {
				t.Fatal(err)
			}

			if err := a.RideTaskRequest(t.Context(), req.ID, "octocat", "billet-cli", true); !errors.Is(err, ErrTaskNotRideable) {
				t.Fatalf("ride: %v, want ErrTaskNotRideable", err)
			}

			if _, _, found, err := a.WorkspaceTask(t.Context(), wsID); err != nil || found {
				t.Errorf("a ride refused wrote the launch's task: found %t (%v)", found, err)
			}

			if got, err := a.TaskRequest(t.Context(), req.ID); err != nil || got.State != workspace.TaskWaiting {
				t.Errorf("the request is %+v (%v), want still waiting", got, err)
			}
		})
	}
}

// AN MCP CLIENT'S CREATE RECORDS ITS TASK WITH THE WORKSPACE, IN ONE TRANSACTION, never beside a
// create's own task, and asks its agent nothing.
func TestAnMCPCreatesTaskIsRecordedWithItsWorkspace(t *testing.T) {
	t.Parallel()

	a, golden := newTaskAllocator(t, TaskWireVersion)

	asked := anAsk("")
	req := taskCreate(golden, "w", nil)
	req.Asked = &asked

	ws, _, err := a.CreateWorkspace(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}

	open, found, err := a.OpenTaskRequest(t.Context(), ws.ID)
	if err != nil || !found || open.State != workspace.TaskWaiting || open.Prompt != asked.Prompt {
		t.Errorf("the create's asked task is %+v, found %t (%v)", open, found, err)
	}

	if _, _, found, err := a.WorkspaceTask(t.Context(), ws.ID); err != nil || found {
		t.Errorf("an asked task was written for the launch: found %t (%v)", found, err)
	}

	both := taskCreate(golden, "both", &Task{Prompt: "Fix it.", Mode: schedule.PermissionAuto})
	both.Asked = &asked

	if _, _, err := a.CreateWorkspace(t.Context(), both); !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("a create with a task and an asked one: %v, want refused", err)
	}
}
