package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/relay/mux"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/workspace"
)

// AN OWNER'S TASK IS ASKED OF ITS WORKSPACE'S RUNNING GUEST, THROUGH THE NODE THAT RUNS IT, ONCE,
// CARRYING THE TASK WHOLE (#1623): accepted, it answers the identity its start is carried out
// under; a working agent, a guest or a node that predates a task, are each refused in a task's own
// words.
func TestAnOwnersTaskIsAskedOfItsGuestThroughItsNode(t *testing.T) {
	t.Parallel()

	running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning, CurrentCompute: "c1"}
	computes := checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}
	request := strings.Repeat("5e", 16)
	task := api.Task{Prompt: "Fix the flaky test.", Mode: schedule.PermissionAcceptEdits, Interrupt: true}

	for name, tc := range map[string]struct {
		plane *agentPlane
		want  *api.Refusal
	}{
		"accepted": {plane: &agentPlane{answer: `{"state":"accepted","request":"` + request + `"}` + "\n"}},
		"working":  {plane: &agentPlane{answer: `{"state":"unsettled","why":"working"}` + "\n"}, want: refuseTaskWorking},
		"a guest that predates it": {plane: &agentPlane{answer: `{"state":"unread","why":"request"}` + "\n"},
			want: refuseTaskGuestTooOld},
		"an older node": {plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrChannelTooOld)},
			want: refuseTaskNodeTooOld},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := &agentStarter{computes: computes, plane: tc.plane}
			got, err := s.task(t.Context(), running, task)

			if tc.want != nil {
				if refused, ok := errors.AsType[*api.Refusal](err); !ok || refused != tc.want || got != "" {
					t.Fatalf("answered %q, %v; want %v", got, err, tc.want)
				}
			} else if err != nil || got != request {
				t.Fatalf("answered %q, %v; want %s", got, err, request)
			}

			want := nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceAgentTask, Compute: "c1",
				Task: &nodeapi.AgentTask{Prompt: task.Prompt, Mode: string(task.Mode), Interrupt: true}}
			if len(tc.plane.opens) != 1 || tc.plane.opens[0].Kind != want.Kind || tc.plane.opens[0].Compute != "c1" ||
				tc.plane.opens[0].Task == nil || *tc.plane.opens[0].Task != *want.Task {
				t.Errorf("opened %+v, want the task whole of c1", tc.plane.opens)
			}
		})
	}
}

// THE LARGEST TASK THE API TAKES FITS THE RELAY'S OPEN (#1623): a prompt of nothing but what JSON
// writes six bytes for, as long as a schedule's bound lets it be, in an open naming a compute,
// within what the mux sends and a node at VersionAgentTask takes.
func TestAnOwnersLargestTaskFitsTheRelaysOpen(t *testing.T) {
	t.Parallel()

	n := 0
	for schedule.CheckPrompt(strings.Repeat("<", n+1)) == nil {
		n++
	}

	if n < 1000 {
		t.Fatalf("a schedule's bound takes only %d escaped characters; the measure is wrong", n)
	}

	raw, err := json.Marshal(nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceAgentTask,
		Compute: strings.Repeat("c", 64), Task: &nodeapi.AgentTask{Prompt: strings.Repeat("<", n),
			Mode: "bypassPermissions", Interrupt: true}})
	if err != nil {
		t.Fatal(err)
	}

	if len(raw) > mux.MaxOpen {
		t.Errorf("the largest task's open is %d bytes, past the relay's %d", len(raw), mux.MaxOpen)
	}
}

// WHAT THE API TAKES IS WHAT A GUEST AT VersionAgentTask TAKES (#1623): the same modes and the same
// bound, so no task the plane sends is refused by the guest for a rule only one of them holds,
// which the plane would word as could-not-tell. Widening either is a later wire's.
func TestTheAPIsTaskIsTheGuestsTask(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"auto", "acceptEdits", "bypassPermissions", "default", "plan", "dontAsk", ""} {
		if schedule.PermissionMode(mode).Settable() != guestcheckout.TaskModes[mode] {
			t.Errorf("mode %q: the API settable %t, the guest takes %t", mode,
				schedule.PermissionMode(mode).Settable(), guestcheckout.TaskModes[mode])
		}
	}

	if schedule.MaxPrompt != guestcheckout.MaxTaskPrompt {
		t.Errorf("the API bounds a prompt at %d bytes, the guest at %d", schedule.MaxPrompt, guestcheckout.MaxTaskPrompt)
	}
}

// A TASK IS NEVER GIVEN WHILE A SCHEDULED RUN HOLDS ITS WORKSPACE, whose end is decided from that
// agent (#1321, #1623): a workspace a run holds is refused, its guest never asked; one none holds
// is asked; and a control plane with no wire says so.
func TestAnOwnersTaskWaitsForAScheduledRun(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	plain := runningWorkspace(t, ctl, a)
	held := scheduledWorkspace(t, a, plain)

	var asked []string

	e := &edgeWorkspaces{a: a, agentTask: func(_ context.Context, ws workspace.Workspace, _ api.Task) (string, error) {
		asked = append(asked, ws.ID)

		return "ok", nil
	}}
	task := api.Task{Prompt: "Fix it.", Mode: schedule.PermissionAuto}

	if _, err := e.GiveTask(t.Context(), held, task); !errors.Is(err, refuseTaskScheduled) {
		t.Errorf("a task for a scheduled run's workspace: %v, want refused", err)
	}

	if got, err := e.GiveTask(t.Context(), plain, task); err != nil || got != "ok" {
		t.Errorf("a task for a workspace no run holds: %q, %v", got, err)
	}

	if len(asked) != 1 || asked[0] != plain.ID {
		t.Errorf("the guest was asked of %v, want %s alone", asked, plain.ID)
	}

	if _, err := (&edgeWorkspaces{a: a}).GiveTask(t.Context(), plain, task); !errors.Is(err, refuseAgentNoWire) {
		t.Errorf("a task with no wire: %v", err)
	}
}
