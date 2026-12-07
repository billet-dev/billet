package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A CONFIRM ON A RUNNING WORKSPACE IS RECORDED AS ITS GUEST ANSWERED, ONCE (#1623): accepted, it is
// delivered under the start its guest named; a definite refusal leaves it waiting, for its owner to
// confirm again once it may be given; an answer lost leaves it unknown, never confirmed again; and
// what its guest is asked is the task's recorded words, never anything else.
func TestAConfirmIsRecordedAsItsGuestAnswered(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		answer  error
		want    workspace.TaskRequestState
		refused bool
	}{
		"accepted":         {want: workspace.TaskDelivered},
		"refused, working": {answer: refuseTaskWorking, want: workspace.TaskWaiting, refused: true},
		"its answer lost":  {answer: refuseAgentUnreached, want: workspace.TaskUnknown, refused: true},
		"anything else":    {answer: errors.New("the relay broke"), want: workspace.TaskUnknown, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctl, a, _ := controllerOver(t)
			ws := runningRow(t, ctl, a)

			var asked []api.Task

			e := &edgeWorkspaces{a: a, now: time.Now, agentTask: func(_ context.Context, _ workspace.Workspace,
				task api.Task,
			) (string, error) {
				asked = append(asked, task)
				if tc.answer != nil {
					return "", tc.answer
				}

				return strings.Repeat("5e", 16), nil
			}}

			req, err := e.AskTask(t.Context(), ws, alloc.TaskAsk{Prompt: "Fix the flaky test.",
				Mode: schedule.PermissionAcceptEdits})
			if err != nil {
				t.Fatal(err)
			}

			got, err := e.ConfirmTask(t.Context(), ws, req.ID, true, "octocat")
			if (err != nil) != tc.refused {
				t.Fatalf("confirmed %+v (%v)", got, err)
			}

			if len(asked) != 1 || asked[0] != (api.Task{Prompt: "Fix the flaky test.",
				Mode: schedule.PermissionAcceptEdits, Interrupt: true}) {
				t.Errorf("its guest was asked %+v, want the recorded words once", asked)
			}

			after, err := a.TaskRequest(t.Context(), req.ID)
			if err != nil || after.State != tc.want {
				t.Fatalf("the task is %+v (%v), want %s", after, err, tc.want)
			}

			if tc.want == workspace.TaskDelivered && (after.StartRequest != strings.Repeat("5e", 16) ||
				got.Request != after.StartRequest) {
				t.Errorf("delivered under %q, answered %q", after.StartRequest, got.Request)
			}

			// ONLY A TASK STILL WAITING IS CONFIRMED AGAIN.
			if _, err := e.ConfirmTask(t.Context(), ws, req.ID, false, "octocat"); (err == nil) ||
				(tc.want == workspace.TaskWaiting) != (len(asked) == 2) {
				t.Errorf("a second confirm: %v, asked %d times", err, len(asked))
			}
		})
	}
}

// A CONFIRM ON A STARTING WORKSPACE WHOSE FIRST LAUNCH CANNOT CARRY IT (a host below the task's wire)
// IS REFUSED, ITS TASK LEFT WAITING and its guest asked nothing; a task of another workspace, or one
// discarded, is no longer the one waiting.
func TestAConfirmItsFirstLaunchCannotCarryWaits(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	running := runningRow(t, ctl, a)

	asked := 0
	e := &edgeWorkspaces{a: a, now: time.Now, agentTask: func(context.Context, workspace.Workspace, api.Task) (string,
		error,
	) {
		asked++

		return "", nil
	}}

	creating := running
	creating.State = workspace.StateCreating

	req, err := e.AskTask(t.Context(), running, alloc.TaskAsk{Prompt: "Fix it.", Mode: schedule.PermissionAuto})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := e.ConfirmTask(t.Context(), creating, req.ID, false, "octocat"); !errors.Is(err,
		refuseTaskNotRideable) {
		t.Errorf("a confirm its first launch cannot carry: %v", err)
	}

	if after, err := a.TaskRequest(t.Context(), req.ID); err != nil || after.State != workspace.TaskWaiting ||
		asked != 0 {
		t.Errorf("the task is %+v (%v) after %d asks, want waiting and nothing asked", after, err, asked)
	}

	other := running
	other.ID = strings.Repeat("0", 32)

	if _, err := e.ConfirmTask(t.Context(), other, req.ID, false, "octocat"); !errors.Is(err, refuseTaskNotWaiting) {
		t.Errorf("another workspace's task: %v", err)
	}

	if _, err := e.DiscardTask(t.Context(), running, req.ID, "octocat"); err != nil {
		t.Fatal(err)
	}

	if _, err := e.ConfirmTask(t.Context(), running, req.ID, false, "octocat"); !errors.Is(err, refuseTaskNotWaiting) {
		t.Errorf("a discarded task: %v", err)
	}
}

// A TASK LEFT DELIVERING PAST ITS LAPSE (its confirm ended before it recorded its guest's answer) IS
// UNKNOWN WHEN NEXT READ, never left open to hold back the next ask.
func TestATaskLeftDeliveringIsUnknownPastItsLapse(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	ws := runningRow(t, ctl, a)

	clock := time.Now()
	e := &edgeWorkspaces{a: a, now: func() time.Time { return clock }}

	req, err := e.AskTask(t.Context(), ws, alloc.TaskAsk{Prompt: "Fix it.", Mode: schedule.PermissionAuto})
	if err != nil {
		t.Fatal(err)
	}

	if err := a.DecideTaskRequest(t.Context(), req.ID, alloc.TaskDecision{From: workspace.TaskWaiting,
		To: workspace.TaskDelivering, By: "octocat"}); err != nil {
		t.Fatal(err)
	}

	if open, found, err := e.OpenTask(t.Context(), ws); err != nil || !found || open.State != workspace.TaskDelivering {
		t.Fatalf("within its lapse: %+v found %t (%v)", open, found, err)
	}

	clock = clock.Add(deliveringLapse + time.Second)

	if _, found, err := e.OpenTask(t.Context(), ws); err != nil || found {
		t.Fatalf("past its lapse it is still open: found %t (%v)", found, err)
	}

	if after, err := a.TaskRequest(t.Context(), req.ID); err != nil || after.State != workspace.TaskUnknown {
		t.Errorf("the task is %+v (%v), want unknown", after, err)
	}
}

// runningRow is runningWorkspace's workspace as the ledger holds it once it runs.
func runningRow(t *testing.T, ctl *workspacectl.Controller, a *alloc.Allocator) workspace.Workspace {
	t.Helper()

	ws, err := a.Workspace(t.Context(), runningWorkspace(t, ctl, a).ID)
	if err != nil || ws.State != workspace.StateRunning {
		t.Fatalf("the workspace is %+v (%v), want running", ws, err)
	}

	return ws
}
