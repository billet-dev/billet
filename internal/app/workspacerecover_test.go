package app

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// recoveryNeeded is a workspace that needs recovery as a resume that can never be told leaves one:
// suspended, its resume's answer lost, and its VMM proved not there, its generation spent and its
// resume request left on it. Its host speaks wire.
func recoveryNeeded(t *testing.T, wire int) (*workspacectl.Controller, *alloc.Allocator, *scriptedWire,
	workspace.Workspace,
) {
	t.Helper()

	ctx := t.Context()
	ctl, a, w := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)

	sealable(t, a)
	atAgentWire(t, a, w, wire)

	if err := ctl.Request(ctx, ws.ID, workspace.RequestSuspend, "test"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 3)

	w.mu.Lock()
	w.loseResume = true
	w.mu.Unlock()

	if err := ctl.Request(ctx, ws.ID, workspace.RequestResume, "test"); err != nil {
		t.Fatalf("request a resume: %v", err)
	}

	passes(t, ctl, 1)

	w.mu.Lock()
	w.loseResume, w.found, w.running = false, false, false
	w.mu.Unlock()

	passes(t, ctl, 4)

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateNeedsRecovery || got.Request != workspace.RequestResume {
		t.Fatalf("the workspace is %s asking %q (%v), want needs_recovery with its resume left on it", got.State,
			got.Request, err)
	}

	return ctl, a, w, got
}

// A WORKSPACE THAT NEEDS RECOVERY IS STARTED AGAIN ON ITS OLD CHECKOUT AT ITS OWNER'S ASKING (#1688,
// ADR-017's fallback): its stale resume answered, its generations discarded on their host with its
// checkout kept, only then a compute placed from a current golden, the checkout's holder moved to
// it, launched as any start with its own volume, and recorded as a recovery; its suspensions are
// given up for good.
func TestARecoveryStartsTheWorkspaceAgainOnItsOldCheckout(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire, ws := recoveryNeeded(t, nodeapi.VersionDiscardKeepVolume)
	launches := wire.count(nodeapi.CommandWorkspaceLaunch)

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover over its stale resume: %v", err)
	}

	got := settleTo(t, ctl, ws.ID, a, workspace.StateRunning)
	if got.State != workspace.StateRunning || got.Request != workspace.RequestNone || got.RecoveredAt == "" ||
		got.Recovery != "" {
		t.Fatalf("the recovered workspace is %s asking %q, recovered at %q, needing recovery for %q; want running, "+
			"answered, recorded and its recovery's reason cleared", got.State, got.Request, got.RecoveredAt, got.Recovery)
	}

	if got.VolumeHolder != got.CurrentCompute || got.CurrentCompute == ws.CurrentCompute {
		t.Errorf("its checkout is held by %s and it runs %s, want its new compute to hold it", got.VolumeHolder,
			got.CurrentCompute)
	}

	// ITS GENERATIONS ARE DISCARDED, ITS CHECKOUT KEPT, BEFORE ITS START.
	wire.mu.Lock()
	discard, launch := -1, -1

	var kept nodeapi.WorkspaceCommand

	for idx := range wire.asked {
		switch c := &wire.asked[idx]; {
		case c.Kind == nodeapi.CommandWorkspaceDiscard && discard < 0:
			discard, kept = idx, *c.Workspace
		case c.Kind == nodeapi.CommandWorkspaceDestroy && discard >= 0:
			t.Errorf("a destroy was asked after the recovery's discard: %+v", c.Workspace)
		case c.Kind == nodeapi.CommandWorkspaceLaunch:
			launch = idx
		}
	}
	floor := wire.floors[nodeapi.CommandWorkspaceDiscard]
	wire.mu.Unlock()

	gens, err := a.Generations(ctx, ws.ID)
	if err != nil || len(gens) == 0 {
		t.Fatalf("the workspace has %d generations (%v)", len(gens), err)
	}

	if discard < 0 || launch < discard || !kept.KeepVolume || kept.Volume != ws.Volume || kept.Workspace != ws.ID ||
		kept.Store != ctlStore || len(kept.Generations) != len(gens) || floor < nodeapi.VersionDiscardKeepVolume {
		t.Fatalf("the discard was asked at %d (%+v, floor %d) and the launch at %d; want its generations discarded, "+
			"its checkout kept, before the launch", discard, kept, floor, launch)
	}

	if n := wire.count(nodeapi.CommandWorkspaceLaunch) - launches; n != 1 {
		t.Errorf("the recovery was launched %d times, want once", n)
	}

	// A LAUNCH, NEVER A FORK, ON ITS OLD VOLUME, CLONING NOTHING OVER A CHECKOUT ITS FIRST CLONE FILLED.
	if sent := lastStart(t, wire, nodeapi.CommandWorkspaceLaunch); sent.Volume != ws.Volume ||
		(ws.Clone != workspace.ClonePending && sent.Clone != nil) {
		t.Errorf("the recovery launched on volume %q cloning %+v, want its old %q and no clone", sent.Volume, sent.Clone,
			ws.Volume)
	}

	// A CONVERSATION ITS HOME DID NOT SAFELY KEEP IS NEVER RESUMED NOR BEGUN AGAIN UNDER ITS ID: its
	// recovery records a new one, kept nowhere yet, which its launch names.
	if ws.Conversation != "" && (got.Conversation == ws.Conversation || got.Conversation == "" ||
		got.ConversationHome != "" || got.ConversationResumed) {
		t.Errorf("the recovery's conversation is %q (home %q, resumed %t), want a new one in place of %q",
			got.Conversation, got.ConversationHome, got.ConversationResumed, ws.Conversation)
	}

	if sent := lastStart(t, wire, nodeapi.CommandWorkspaceLaunch); sent.AgentConversation != "" &&
		(sent.AgentConversation != got.Conversation || sent.AgentResume) {
		t.Errorf("the recovery's launch named conversation %q resuming %t, want %q begun", sent.AgentConversation,
			sent.AgentResume, got.Conversation)
	}

	// ITS SUSPENSIONS ARE GIVEN UP: none is ever resumed.
	for idx := range gens {
		if gens[idx].State != workspace.GenerationInvalid && gens[idx].State != workspace.GenerationConsumed {
			t.Errorf("generation %s is %s after the recovery, want given up", gens[idx].ID, gens[idx].State)
		}
	}

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestResume, "octocat"); !errors.Is(err,
		alloc.ErrWorkspaceRefused) {
		t.Errorf("a resume of the recovered workspace: %v, want refused", err)
	}
}

// A RECOVERY ASKS NO NODE BELOW THE WIRE THAT KEEPS A CHECKOUT TO DISCARD ANYTHING (#1688): an older
// node would drop the asking unread and discard the checkout, so the recovery waits, its request
// outstanding and nothing placed, until its node speaks it.
func TestARecoveryNeverAsksAnOlderNodeToKeepItsCheckout(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire, ws := recoveryNeeded(t, nodeapi.VersionDiscardKeepVolume-1)
	discards, launches := wire.count(nodeapi.CommandWorkspaceDiscard), wire.count(nodeapi.CommandWorkspaceLaunch)

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover: %v", err)
	}

	passes(t, ctl, 4)

	if n, l := wire.count(nodeapi.CommandWorkspaceDiscard)-discards,
		wire.count(nodeapi.CommandWorkspaceLaunch)-launches; n != 0 || l != 0 {
		t.Fatalf("a node below the wire was asked %d discards and %d launches, want none", n, l)
	}

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateNeedsRecovery ||
		got.Request != workspace.RequestRecover {
		t.Fatalf("the workspace is %s asking %q (%v), want its recovery waiting", got.State, got.Request, err)
	}

	// AND ONCE ITS NODE SPEAKS IT, THE RECOVERY GOES ON.
	atAgentWire(t, a, wire, nodeapi.VersionDiscardKeepVolume)

	if got := settleTo(t, ctl, ws.ID, a, workspace.StateRunning); got.State != workspace.StateRunning {
		t.Fatalf("the workspace is %s once its node speaks the wire, want running", got.State)
	}
}

// A RECOVERY'S START THAT PROVABLY NEVER STARTED LEAVES THE WORKSPACE NEEDING RECOVERY, ITS CHECKOUT
// KEPT (#1688): never destroyed as a first start that never ran is, its storage never discarded,
// and its request answered, so its owner decides again.
func TestARecoveryThatNeverStartedKeepsItsCheckout(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire, ws := recoveryNeeded(t, nodeapi.VersionDiscardKeepVolume)

	wire.mu.Lock()
	wire.goldenAbsent = true
	wire.mu.Unlock()

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover: %v", err)
	}

	passes(t, ctl, 6)

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateNeedsRecovery || got.Request != workspace.RequestNone {
		t.Fatalf("a recovery that never started left the workspace %s asking %q (%v), want needs_recovery, "+
			"answered", got.State, got.Request, err)
	}

	wire.mu.Lock()
	defer wire.mu.Unlock()

	for idx := range wire.asked {
		if c := &wire.asked[idx]; c.Kind == nodeapi.CommandWorkspaceDiscard && !c.Workspace.KeepVolume {
			t.Fatalf("a recovery that never started discarded its checkout: %+v", c.Workspace)
		}
	}
}

// A RECOVERY BEGINS ONCE: a second begin of the same recovery is refused, its compute placed once.
func TestARecoveryBeginsOnce(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	_, a, _, ws := recoveryNeeded(t, nodeapi.VersionDiscardKeepVolume)

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover: %v", err)
	}

	asked, err := a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatalf("Workspace: %v", err)
	}

	if _, err := a.BeginRecover(ctx, ws.ID, asked.Epoch, asked.GoldenID, "", false); err != nil {
		t.Fatalf("BeginRecover: %v", err)
	}

	if _, err := a.BeginRecover(ctx, ws.ID, asked.Epoch, asked.GoldenID, "", false); !errors.Is(err, alloc.ErrFenced) &&
		!errors.Is(err, alloc.ErrWorkspaceRefused) {
		t.Fatalf("a second BeginRecover: %v, want fenced or refused", err)
	}

	computes, err := a.WorkspaceComputesOf(ctx, ws.ID)
	if err != nil {
		t.Fatalf("WorkspaceComputesOf: %v", err)
	}

	placed := 0

	for idx := range computes {
		if computes[idx].Phase.Charged() {
			placed++
		}
	}

	if placed != 1 {
		t.Errorf("%d computes are charged after two begins, want one", placed)
	}
}

// A RECOVERY IS ASKED ONLY OF A WORKSPACE THAT NEEDS RECOVERY, and a removal outstanding holds it
// out.
func TestARecoveryIsAskedOnlyOfOneThatNeedsIt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, _ := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); !errors.Is(err, alloc.ErrWorkspaceRefused) {
		t.Errorf("a recovery of a running workspace: %v, want refused", err)
	}

	// A SUSPEND LEFT ON ONE THAT NEEDS RECOVERY IS ANSWERED BY ITS RECOVERY, as a resume is.
	ctl3, a3, _ := controllerOver(t)
	left := runningWorkspace(t, ctl3, a3)

	sealable(t, a3)

	if err := a3.RequestSuspend(ctx, left.ID, "octocat", false); err != nil {
		t.Fatalf("RequestSuspend: %v", err)
	}

	read, err := a3.Workspace(ctx, left.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := a3.MoveWorkspace(ctx, alloc.WorkspaceChange{ID: left.ID, Epoch: read.Epoch,
		To: workspace.StateNeedsRecovery}); err != nil {
		t.Fatalf("MoveWorkspace: %v", err)
	}

	if err := a3.RequestRecover(ctx, left.ID, "octocat"); err != nil {
		t.Errorf("a recovery over a suspend left on it: %v, want it answered and the recovery recorded", err)
	}

	_, a2, _, needs := recoveryNeeded(t, nodeapi.VersionDiscardKeepVolume)

	if err := a2.RequestRemoval(ctx, needs.ID, "octocat", false); err != nil {
		t.Fatalf("RequestRemoval: %v", err)
	}

	if err := a2.RequestRecover(ctx, needs.ID, "octocat"); !errors.Is(err, alloc.ErrWorkspaceRefused) {
		t.Errorf("a recovery with a removal outstanding: %v, want refused", err)
	}
}
