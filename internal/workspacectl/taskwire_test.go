package workspacectl

import (
	"errors"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/schedule"
)

// A WORKSPACE WITH A TASK IS CREATED WITH IT AND PLACED ONLY WHERE ITS FIRST LAUNCH CAN CARRY IT
// (#519): a launch carrying a prompt is made only at VersionScheduledRuns, so a create asking a
// task of a deployment whose node is older is refused for that node, not placed there to be
// held; one with no task asks nothing more of a node.
func TestATaskedWorkspaceIsPlacedWhereItsLaunchCanCarryIt(t *testing.T) {
	t.Parallel()

	task := &alloc.Task{Prompt: "Fix the flaky test.", Mode: schedule.PermissionAuto}

	h := newNetworkHarness(t, ceiling)
	g := h.publish(t, nil)

	ws, err := h.req.Create(t.Context(), CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: netRepository, Name: "tasked", GoldenID: g.ID, By: "test", Task: task})
	if err != nil {
		t.Fatalf("Create with a task: %v", err)
	}

	prompt, mode, found, err := h.a.WorkspaceTask(t.Context(), ws.ID)
	if err != nil || !found || prompt != task.Prompt || mode != task.Mode {
		t.Fatalf("the recorded task: %q %q found %t, %v", prompt, mode, found, err)
	}

	old := newNetworkHarnessAt(t, ceiling, nodeapi.VersionScheduledRuns-1)
	og := old.publish(t, nil)

	if _, err := old.req.Create(t.Context(), CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: netRepository, Name: "tasked", GoldenID: og.ID, By: "test", Task: task}); !errors.Is(err,
		alloc.ErrNodeTooOld) {
		t.Errorf("a task on a deployment whose node is below VersionScheduledRuns: %v, want ErrNodeTooOld", err)
	}

	if _, err := old.create(t, "plain", og.ID, nil); err != nil {
		t.Errorf("a create with no task on that node: %v", err)
	}
}
