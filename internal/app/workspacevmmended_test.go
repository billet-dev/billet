package app

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A WORKSPACE WHOSE VMM ITS HOST PROVED ENDED BY ITSELF NEEDS RECOVERY, AND ITS VMM IS STOPPED (#1798):
// it is recorded as needing recovery at once, its compute still charged; nothing is released while
// the stop is not proved, which is asked again; and once its teardown proves it gone it is released.
func TestAWorkspaceWhoseVMMEndedNeedsRecovery(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t, workspacectl.WithAbsence(0, time.Hour))
	ws := runningWorkspace(t, ctl, a)

	atAgentWire(t, a, wire, nodeapi.VersionVMMEnded)

	wire.mu.Lock()
	wire.found, wire.running, wire.ended, wire.stopUnproved = true, false, true, true
	wire.mu.Unlock()

	destroys := wire.count(nodeapi.CommandWorkspaceDestroy)

	passes(t, ctl, 3)

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateNeedsRecovery || got.CurrentCompute != ws.CurrentCompute ||
		!strings.Contains(got.Recovery, "ended by itself") {
		t.Fatalf("the workspace is %s on %s for %q (%v), want needing recovery on its compute", got.State,
			got.CurrentCompute, got.Recovery, err)
	}

	cmp, err := a.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil || !cmp.Phase.Charged() {
		t.Fatalf("its compute is %s (%v) while its stop is not proved, want still charged", cmp.Phase, err)
	}

	if n := wire.count(nodeapi.CommandWorkspaceDestroy) - destroys; n < 2 {
		t.Errorf("its VMM's stop was asked %d times while unproved, want it asked again", n)
	}

	wire.mu.Lock()
	wire.stopUnproved = false
	wire.mu.Unlock()

	passes(t, ctl, 3)

	if cmp, err := a.WorkspaceCompute(ctx, ws.CurrentCompute); err != nil || cmp.Phase != workspace.PhaseGone {
		t.Errorf("its compute is %s (%v) once its stop is proved, want gone", cmp.Phase, err)
	}

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateNeedsRecovery {
		t.Errorf("the workspace is %s (%v) after its stop, want still needing recovery", got.State, err)
	}
}

// A VMM NOT PROVED ENDED LEAVES ITS WORKSPACE RUNNING (#1798): one found not running but not proved
// ended (paused, or unreadable), and one a node below the wire says ended, whose word is not read.
func TestAVMMNotProvedEndedLeavesItsWorkspaceRunning(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		wire  int
		ended bool
	}{
		"found, not running, not proved ended": {wire: nodeapi.VersionVMMEnded},
		"said ended by a node below the wire":  {wire: nodeapi.VersionVMMEnded - 1, ended: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			ctl, a, wire := controllerOver(t, workspacectl.WithAbsence(0, time.Hour))
			ws := runningWorkspace(t, ctl, a)

			atAgentWire(t, a, wire, tc.wire)

			wire.mu.Lock()
			wire.found, wire.running, wire.ended = true, false, tc.ended
			wire.mu.Unlock()

			destroys, finds := wire.count(nodeapi.CommandWorkspaceDestroy), wire.count(nodeapi.CommandWorkspaceFind)

			passes(t, ctl, 3)

			// ITS HOST WAS ASKED, so what is left running was looked at.
			if n := wire.count(nodeapi.CommandWorkspaceFind) - finds; n == 0 {
				t.Fatalf("its host was asked no find, so nothing was looked at")
			}

			if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateRunning {
				t.Errorf("the workspace is %s (%v), want running", got.State, err)
			}

			if n := wire.count(nodeapi.CommandWorkspaceDestroy) - destroys; n != 0 {
				t.Errorf("its VMM was stopped %d times, want never", n)
			}
		})
	}
}

// A RECOVERY WHOSE START'S VMM ENDED IS ANSWERED (#1798, #1688): it needs recovery again, its request
// answered, so it is never asked again of itself.
func TestARecoveryWhoseVMMEndedIsAnswered(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	_, a, _, ws := recoveryNeeded(t, nodeapi.VersionVMMEnded)

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover: %v", err)
	}

	asked, err := a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	cmp, err := a.BeginRecover(ctx, ws.ID, asked.Epoch, asked.GoldenID, "", false)
	if err != nil {
		t.Fatalf("BeginRecover: %v", err)
	}

	creating, err := a.Workspace(ctx, ws.ID)
	if err != nil || creating.State != workspace.StateCreating || creating.Request != workspace.RequestRecover {
		t.Fatalf("the recovering workspace is %s asking %q (%v), want creating its recovery", creating.State,
			creating.Request, err)
	}

	// ANOTHER COMPUTE'S END MOVES NOTHING, and an epoch read before is fenced.
	if err := a.MarkWorkspaceVMMEnded(ctx, ws.ID, creating.Epoch, strings.Repeat("e", 32)); err != nil {
		t.Fatalf("MarkWorkspaceVMMEnded of another compute: %v", err)
	}

	if err := a.MarkWorkspaceVMMEnded(ctx, ws.ID, asked.Epoch, cmp.ID); !errors.Is(err, alloc.ErrFenced) {
		t.Errorf("MarkWorkspaceVMMEnded at an epoch read before: %v, want fenced", err)
	}

	if still, err := a.Workspace(ctx, ws.ID); err != nil || still.State != workspace.StateCreating ||
		still.Request != workspace.RequestRecover {
		t.Fatalf("after another compute's end and a fenced one the workspace is %s asking %q (%v), want unmoved",
			still.State, still.Request, err)
	}

	if err := a.MarkWorkspaceVMMEnded(ctx, ws.ID, creating.Epoch, cmp.ID); err != nil {
		t.Fatalf("MarkWorkspaceVMMEnded: %v", err)
	}

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateNeedsRecovery || got.Request != workspace.RequestNone ||
		got.CurrentCompute != cmp.ID {
		t.Fatalf("a recovery whose VMM ended left the workspace %s asking %q on %s (%v), want needing recovery, "+
			"answered, its compute kept", got.State, got.Request, got.CurrentCompute, err)
	}
}

// A WORKSPACE ALREADY NEEDING RECOVERY IS NOT MOVED AGAIN BY ITS VMM'S END (#1798): its reason and a
// recovery its owner asked since stand.
func TestAnEndedVMMMovesNoWorkspaceAlreadyNeedingRecovery(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	_, a, _, ws := recoveryNeeded(t, nodeapi.VersionVMMEnded)

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover: %v", err)
	}

	asked, err := a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.MarkWorkspaceVMMEnded(ctx, ws.ID, asked.Epoch, asked.CurrentCompute); err != nil {
		t.Fatalf("MarkWorkspaceVMMEnded: %v", err)
	}

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateNeedsRecovery || got.Request != workspace.RequestRecover ||
		got.Recovery != asked.Recovery {
		t.Errorf("the workspace is %s asking %q for %q (%v), want unmoved: asking recover for %q", got.State,
			got.Request, got.Recovery, err, asked.Recovery)
	}
}

// A SUSPEND REFUSED BECAUSE ITS VMM ENDED LEAVES ITS WORKSPACE NEEDING RECOVERY AT ONCE (#1798), never
// running on nothing until its next look: its generation is given up. Its host is asked about its VMM
// only once an hour here, so the refusal alone moves it.
func TestASuspendRefusedForAnEndedVMMNeedsRecovery(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t, workspacectl.WithAbsence(time.Hour, time.Hour))
	ws := runningWorkspace(t, ctl, a)

	sealable(t, a)
	atAgentWire(t, a, wire, nodeapi.VersionVMMEnded)

	wire.mu.Lock()
	wire.suspendAborts, wire.suspendEnded = true, true
	wire.found, wire.running, wire.ended = true, false, true
	wire.mu.Unlock()

	if err := ctl.Suspend(ctx, ws.ID, "octocat", false); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 1)

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateNeedsRecovery {
		t.Fatalf("a suspend refused for its VMM's end left the workspace %s (%v), want needing recovery at once",
			got.State, err)
	}

	gens, err := a.Generations(ctx, ws.ID)
	if err != nil || len(gens) != 1 || gens[0].State != workspace.GenerationInvalid {
		t.Errorf("its generations are %+v (%v), want the one given up", gens, err)
	}
}

// A SUSPEND'S ABORT SAID ENDED BY A NODE BELOW THE WIRE IS AN ABORT AS BEFORE (#1798): its word is not
// read, and the workspace runs on.
func TestASuspendsEndedFromANodeBelowTheWireIsNotRead(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t, workspacectl.WithAbsence(time.Hour, time.Hour))
	ws := runningWorkspace(t, ctl, a)

	sealable(t, a)
	atAgentWire(t, a, wire, nodeapi.VersionVMMEnded-1)

	wire.mu.Lock()
	wire.suspendAborts, wire.suspendEnded = true, true
	wire.mu.Unlock()

	if err := ctl.Suspend(ctx, ws.ID, "octocat", false); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 1)

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateRunning {
		t.Errorf("an abort said ended by a node below the wire left the workspace %s (%v), want running", got.State,
			err)
	}
}
