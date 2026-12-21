package app

import (
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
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

	// RECOVERED AGAIN, IT ASKS NO HOST TO DISCARD WHAT ITS FIRST RECOVERY GAVE UP: no generation holds
	// anything any more.
	discards := wire.count(nodeapi.CommandWorkspaceDiscard)

	wire.mu.Lock()
	wire.launchStopped = false
	wire.mu.Unlock()

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover again: %v", err)
	}

	if again := settleTo(t, ctl, ws.ID, a, workspace.StateRunning); again.State != workspace.StateRunning {
		t.Fatalf("the workspace recovered again is %s, want running", again.State)
	}

	if n := wire.count(nodeapi.CommandWorkspaceDiscard) - discards; n != 0 {
		t.Errorf("recovering it again asked %d discards, want none", n)
	}
}

// A RECOVERY IS BEGUN ONLY WHERE IT IS OUTSTANDING AND EVERY VMM IS PROVED GONE (#1688), each refused
// on its own: a workspace that needs recovery with none asked, and one whose VMM is still charged.
func TestARecoveryIsBegunOnlyOnItsProof(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	_, a, _, ws := recoveryNeeded(t, nodeapi.VersionDiscardKeepVolume)

	if _, err := a.BeginRecover(ctx, ws.ID, ws.Epoch, ws.GoldenID, "", false); !errors.Is(err, alloc.ErrWorkspaceRefused) ||
		!strings.Contains(err.Error(), "with no recovery outstanding") {
		t.Errorf("a begin with no recovery asked: %v, want refused for that", err)
	}

	// A GOLDEN REPLACED SINCE ITS CALLER CHOSE IT IS CHOSEN AGAIN, NEVER A REFUSAL.
	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover: %v", err)
	}

	if err := a.RetireGolden(ctx, ws.GoldenID); err != nil {
		t.Fatalf("RetireGolden: %v", err)
	}

	recovering, err := a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.BeginRecover(ctx, ws.ID, recovering.Epoch, ws.GoldenID, "", false); !errors.Is(err,
		alloc.ErrFenced) {
		t.Errorf("a begin from a golden retired since it was chosen: %v, want fenced", err)
	}

	ctl2, a2, _ := controllerOver(t)
	running := runningWorkspace(t, ctl2, a2)

	read, err := a2.Workspace(ctx, running.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := a2.MoveWorkspace(ctx, alloc.WorkspaceChange{ID: running.ID, Epoch: read.Epoch,
		To: workspace.StateNeedsRecovery}); err != nil {
		t.Fatalf("MoveWorkspace: %v", err)
	}

	if err := a2.RequestRecover(ctx, running.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover: %v", err)
	}

	asked, err := a2.Workspace(ctx, running.ID)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a2.BeginRecover(ctx, running.ID, asked.Epoch, asked.GoldenID, "", false); !errors.Is(err,
		alloc.ErrWorkspaceRefused) || !strings.Contains(err.Error(), "is not proved gone") {
		t.Errorf("a begin with its VMM still charged: %v, want refused for that", err)
	}
}

// A RECOVERY WAITING CANNOT CARRY OUT IS ANSWERED, SAYING WHY (#1688): with no golden of its repository
// published in the store its checkout is in, the request is answered and the workspace needs recovery,
// its reason saying so, and nothing is launched.
func TestARecoveryWithNoGoldenIsAnsweredWithItsReason(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire, ws := recoveryNeeded(t, nodeapi.VersionDiscardKeepVolume)

	if err := a.RetireGolden(ctx, ws.GoldenID); err != nil {
		t.Fatalf("RetireGolden: %v", err)
	}

	launches := wire.count(nodeapi.CommandWorkspaceLaunch)
	discards := wire.count(nodeapi.CommandWorkspaceDiscard)

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover: %v", err)
	}

	passes(t, ctl, 4)

	// NOTHING GIVEN UP FOR IT (#2336): its generation is claimed, which a recovery that began would discard.
	if n := wire.count(nodeapi.CommandWorkspaceDiscard) - discards; n != 0 {
		t.Errorf("a recovery refused for having no golden discarded its generations %d times", n)
	}

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateNeedsRecovery || got.Request != workspace.RequestNone ||
		!strings.Contains(got.Recovery, "no golden of") {
		t.Fatalf("a recovery with no golden left the workspace %s asking %q, needing recovery for %q (%v); want it "+
			"answered with its reason", got.State, got.Request, got.Recovery, err)
	}

	if n := wire.count(nodeapi.CommandWorkspaceLaunch) - launches; n != 0 {
		t.Errorf("a recovery with no golden launched %d times", n)
	}
}
