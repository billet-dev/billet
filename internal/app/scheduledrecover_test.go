package app

import (
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// A SCHEDULED RUN'S PROMPT IS ASKED IN ONE VM OF ITS CREATE (#2006): its create's launch carries it,
// and a recovery of the workspace, the one way a creating workspace is launched again on a compute of
// its own, begins a new conversation asking nothing, so no second VM asks it on a fresh root disk.
func TestARecoveryOfAScheduledRunsWorkspaceAsksNoPrompt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, w := controllerOver(t)
	scheduled := scheduledWorkspace(t, a, runningWorkspace(t, ctl, a))

	sealable(t, a)
	atAgentWire(t, a, w, nodeapi.Version)

	if got := settleTo(t, ctl, scheduled.ID, a, workspace.StateRunning); got.State != workspace.StateRunning {
		t.Fatalf("the scheduled run's workspace is %s, want running", got.State)
	}

	if first := launchOf(t, w, scheduled.CurrentCompute); first.AgentPrompt == "" {
		t.Fatalf("the create's launch asked nothing: %+v", first)
	}

	// ITS VMM LOST AS A RESUME'S ANSWER IS, as recoveryNeeded loses it, so it needs recovery.
	if err := ctl.Request(ctx, scheduled.ID, workspace.RequestSuspend, "test"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 3)

	w.mu.Lock()
	w.loseResume = true
	w.mu.Unlock()

	if err := ctl.Request(ctx, scheduled.ID, workspace.RequestResume, "test"); err != nil {
		t.Fatalf("request a resume: %v", err)
	}

	passes(t, ctl, 1)

	w.mu.Lock()
	w.loseResume, w.found, w.running = false, false, false
	w.mu.Unlock()

	passes(t, ctl, 4)

	if got, err := a.Workspace(ctx, scheduled.ID); err != nil || got.State != workspace.StateNeedsRecovery {
		t.Fatalf("the workspace is %s (%v), want needs_recovery", got.State, err)
	}

	if err := a.RequestRecover(ctx, scheduled.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover: %v", err)
	}

	got := settleTo(t, ctl, scheduled.ID, a, workspace.StateRunning)
	if got.State != workspace.StateRunning || got.RecoveredAt == "" || got.CurrentCompute == scheduled.CurrentCompute {
		t.Fatalf("the recovery left the workspace %s on %s (recovered %q), want running on a compute of its own",
			got.State, got.CurrentCompute, got.RecoveredAt)
	}

	// A CONVERSATION BEGUN, NOT RESUMED, so only taskOf keeps the prompt off it.
	if sent := launchOf(t, w, got.CurrentCompute); sent.AgentConversation == "" || sent.AgentResume ||
		sent.AgentPrompt != "" || sent.AgentPermissionMode != "" {
		t.Errorf("the recovery's launch began %q resuming %t asking %q in %q, want a conversation begun asking "+
			"nothing", sent.AgentConversation, sent.AgentResume, sent.AgentPrompt, sent.AgentPermissionMode)
	}
}

// launchOf is the last launch w was asked of compute.
func launchOf(t *testing.T, w *scriptedWire, compute string) nodeapi.WorkspaceCommand {
	t.Helper()

	w.mu.Lock()
	defer w.mu.Unlock()

	for i := len(w.asked) - 1; i >= 0; i-- {
		if c := w.asked[i]; c.Kind == nodeapi.CommandWorkspaceLaunch && c.Workspace != nil &&
			c.Workspace.Compute == compute {
			return *c.Workspace
		}
	}

	t.Fatalf("no launch of %s was asked", compute)

	return nodeapi.WorkspaceCommand{}
}
