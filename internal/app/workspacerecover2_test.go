package app

import (
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// A RECOVERY STOPS, ON PROOF, A VMM ITS WORKSPACE STILL HAS BEFORE ANYTHING ELSE (#1688, ADR-017):
// one a suspension that failed left running is stopped at its owner's asking, and only once it is
// proved gone is a compute placed for the recovery, so two VMMs never reach one checkout.
func TestARecoveryStopsAVMMStillChargedFirst(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)

	atAgentWire(t, a, wire, nodeapi.VersionDiscardKeepVolume)

	ws, err := a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatalf("Workspace: %v", err)
	}

	// AS A SUSPENSION WHOSE UNDO WAS NOT PROVED LEAVES IT: needing recovery, its VMM still charged.
	if err := a.MoveWorkspace(ctx, alloc.WorkspaceChange{ID: ws.ID, Epoch: ws.Epoch,
		To: workspace.StateNeedsRecovery}); err != nil {
		t.Fatalf("MoveWorkspace: %v", err)
	}

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover: %v", err)
	}

	got := settleTo(t, ctl, ws.ID, a, workspace.StateRunning)
	if got.State != workspace.StateRunning || got.CurrentCompute == ws.CurrentCompute {
		t.Fatalf("the recovery left the workspace %s on compute %s, want running on a new one", got.State,
			got.CurrentCompute)
	}

	old, err := a.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil || old.Phase != workspace.PhaseGone {
		t.Errorf("its old VMM is %s (%v), want proved gone", old.Phase, err)
	}

	wire.mu.Lock()
	defer wire.mu.Unlock()

	stopped, launched := -1, -1

	for idx := range wire.asked {
		switch c := &wire.asked[idx]; {
		case c.Kind == nodeapi.CommandWorkspaceDestroy && c.Workspace.Compute == ws.CurrentCompute && stopped < 0:
			stopped = idx
		case c.Kind == nodeapi.CommandWorkspaceLaunch && c.Workspace.Compute == got.CurrentCompute:
			launched = idx
		}
	}

	if stopped < 0 || launched < stopped {
		t.Errorf("its old VMM was stopped at %d and the recovery launched at %d, want the stop first", stopped,
			launched)
	}
}

// A RECOVERY WHOSE START ENDED IS ANSWERED, NEVER ASKED AGAIN OF ITSELF (#1688): the workspace needs
// recovery again, its request answered, and nothing more is launched until its owner asks.
func TestARecoveryWhoseStartEndedIsAnswered(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire, ws := recoveryNeeded(t, nodeapi.VersionDiscardKeepVolume)

	wire.mu.Lock()
	wire.launchStopped = true
	wire.mu.Unlock()

	launches := wire.count(nodeapi.CommandWorkspaceLaunch)

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover: %v", err)
	}

	passes(t, ctl, 6)

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateNeedsRecovery || got.Request != workspace.RequestNone {
		t.Fatalf("a recovery whose start ended left the workspace %s asking %q (%v), want needs_recovery, answered",
			got.State, got.Request, err)
	}

	asked := wire.count(nodeapi.CommandWorkspaceLaunch)
	if asked-launches != 1 {
		t.Errorf("the recovery was launched %d times, want once", asked-launches)
	}

	passes(t, ctl, 4)

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != asked {
		t.Errorf("%d more launches after the recovery was answered, want none", n-asked)
	}
}
