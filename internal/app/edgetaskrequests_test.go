package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// cliDecider is the owner deciding a task through billet's command line, their own hand (#1656).
var cliDecider = api.Decider{By: "octocat", Client: "billet-cli", OwnHand: true}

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

			got, err := e.ConfirmTask(t.Context(), ws, req.ID, true, cliDecider)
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

			// SETTLED WITH THE GRANT THAT CONFIRMED IT, whatever its guest answered (#1656).
			if after.DecidedBy != "octocat" || after.DecidedByClient != "billet-cli" || !after.DecidedOwnHand {
				t.Errorf("settled as decided by %q through %q, own hand %t", after.DecidedBy, after.DecidedByClient,
					after.DecidedOwnHand)
			}

			if tc.want == workspace.TaskDelivered && (after.StartRequest != strings.Repeat("5e", 16) ||
				got.Request != after.StartRequest) {
				t.Errorf("delivered under %q, answered %q", after.StartRequest, got.Request)
			}

			// ONLY A TASK STILL WAITING IS CONFIRMED AGAIN.
			if _, err := e.ConfirmTask(t.Context(), ws, req.ID, false, cliDecider); (err == nil) ||
				(tc.want == workspace.TaskWaiting) != (len(asked) == 2) {
				t.Errorf("a second confirm: %v, asked %d times", err, len(asked))
			}
		})
	}
}

// A CONFIRM ON A STARTING WORKSPACE WHOSE FIRST LAUNCH CANNOT CARRY IT IS REFUSED, ITS TASK LEFT
// WAITING and its guest asked nothing: here a workspace the controller created and has not
// launched, on a host registered below the task's wire. A task of another workspace, or one
// discarded, is no longer the one waiting.
func TestAConfirmItsFirstLaunchCannotCarryWaits(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	running := runningRow(t, ctl, a)

	made, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "starting", GoldenID: running.GoldenID, By: "test"})
	if err != nil {
		t.Fatal(err)
	}

	creating, err := a.Workspace(t.Context(), made.ID)
	if err != nil || creating.State != workspace.StateCreating || creating.CurrentCompute == "" {
		t.Fatalf("the new workspace is %+v (%v), want creating with its compute", creating, err)
	}

	asked := 0
	e := &edgeWorkspaces{a: a, now: time.Now, agentTask: func(context.Context, workspace.Workspace, api.Task) (string,
		error,
	) {
		asked++

		return "", nil
	}}

	req, err := e.AskTask(t.Context(), creating, alloc.TaskAsk{Prompt: "Fix it.", Mode: schedule.PermissionAuto})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := e.ConfirmTask(t.Context(), creating, req.ID, false, cliDecider); !errors.Is(err,
		refuseTaskNotRideable) {
		t.Errorf("a confirm its first launch cannot carry: %v", err)
	}

	if after, err := a.TaskRequest(t.Context(), req.ID); err != nil || after.State != workspace.TaskWaiting ||
		asked != 0 {
		t.Errorf("the task is %+v (%v) after %d asks, want waiting and nothing asked", after, err, asked)
	}

	if _, _, found, err := a.WorkspaceTask(t.Context(), creating.ID); err != nil || found {
		t.Errorf("a refused ride wrote the launch's task: found %t (%v)", found, err)
	}

	if _, err := e.ConfirmTask(t.Context(), running, req.ID, false, cliDecider); !errors.Is(err,
		refuseTaskNotWaiting) {
		t.Errorf("another workspace's task: %v", err)
	}

	connector := api.Decider{By: "octocat", Client: "billet-client.eyJuIjoiQ2xhdWRlIn0"}

	discarded, err := e.DiscardTask(t.Context(), creating, req.ID, connector)
	if err != nil {
		t.Fatal(err)
	}

	// DISCARDED BY THE GRANT THAT DISCARDED IT, as answered and as the ledger holds it (#1656).
	if read, err := a.TaskRequest(t.Context(), req.ID); err != nil || read.DecidedByClient != connector.Client ||
		read.DecidedOwnHand || discarded.DecidedByClient != connector.Client || discarded.DecidedOwnHand {
		t.Errorf("a discard reads through %q (%v), answered through %q", read.DecidedByClient, err,
			discarded.DecidedByClient)
	}

	if _, err := e.ConfirmTask(t.Context(), creating, req.ID, false, cliDecider); !errors.Is(err,
		refuseTaskNotWaiting) {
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

// A CONFIRM IS NEVER CARRIED INTO A SCHEDULED RUN'S AGENT (#1321, #1623), whichever path its
// workspace's state takes: refused, the task left waiting and its guest asked nothing.
func TestAConfirmWaitsForAScheduledRun(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	held := scheduledWorkspace(t, a, runningRow(t, ctl, a))

	asked := 0
	e := &edgeWorkspaces{a: a, now: time.Now, agentTask: func(context.Context, workspace.Workspace, api.Task) (string,
		error,
	) {
		asked++

		return strings.Repeat("5e", 16), nil
	}}

	req, err := e.AskTask(t.Context(), held, alloc.TaskAsk{Prompt: "Fix it.", Mode: schedule.PermissionAuto})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := e.ConfirmTask(t.Context(), held, req.ID, false, cliDecider); !errors.Is(err, refuseTaskScheduled) {
		t.Errorf("a confirm into a scheduled run's workspace (%s): %v, want refused", held.State, err)
	}

	if after, err := a.TaskRequest(t.Context(), req.ID); err != nil || after.State != workspace.TaskWaiting ||
		asked != 0 {
		t.Errorf("the task is %+v (%v) after %d asks, want waiting and nothing asked", after, err, asked)
	}
}

// A CONFIRM THAT RIDES A WORKSPACE'S FIRST LAUNCH RECORDS THE GRANT THAT CONFIRMED IT (#1656): a
// workspace the controller created and has not launched, on a host at the task's wire, carries the
// task on that launch, and the request is recorded decided by the confirming grant's client and
// own hand, as every other decision is.
func TestAConfirmThatRidesRecordsItsGrant(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	running := runningRow(t, ctl, a)

	made, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "starting", GoldenID: running.GoldenID, By: "test"})
	if err != nil {
		t.Fatal(err)
	}

	// ITS HOST AT THE TASK'S WIRE, so its first launch may carry the task.
	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: ctlNode, Provider: config.ProviderFirecracker, VCPU: 16, Memory: 64 * config.GiB,
		WireMin: nodeapi.MinVersion, WireMax: nodeapi.Version, WireVersion: nodeapi.Version,
		RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: ctlStore, SuspendsWorkspaces: true,
	}); err != nil {
		t.Fatal(err)
	}

	creating, err := a.Workspace(t.Context(), made.ID)
	if err != nil || creating.State != workspace.StateCreating {
		t.Fatalf("the new workspace is %+v (%v), want creating", creating, err)
	}

	e := &edgeWorkspaces{a: a, now: time.Now}

	req, err := e.AskTask(t.Context(), creating, alloc.TaskAsk{Prompt: "Fix it.", Mode: schedule.PermissionAuto})
	if err != nil {
		t.Fatal(err)
	}

	session := api.Decider{By: "octocat", Client: "session", OwnHand: true}

	got, err := e.ConfirmTask(t.Context(), creating, req.ID, false, session)
	if err != nil || !got.Rode {
		t.Fatalf("a confirm its first launch can carry answered %+v (%v), want it ridden", got, err)
	}

	after, err := a.TaskRequest(t.Context(), req.ID)
	if err != nil || after.State != workspace.TaskDelivered || after.DecidedBy != "octocat" ||
		after.DecidedByClient != "session" || !after.DecidedOwnHand {
		t.Errorf("the ridden task reads %+v (%v); want delivered, decided by the session's grant", after, err)
	}
}
