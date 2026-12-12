package alloc

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// reregisterSuspends registers the workspace host again, saying whether it suspends.
func reregisterSuspends(t *testing.T, a *Allocator, suspends bool) int64 {
	t.Helper()

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces = suspends

	epoch, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	return epoch
}

// A SUSPEND ITS HOST CAN NO LONGER CARRY OUT IS ANSWERED, NEVER HELD (#1430): a host that registered
// since the suspend was accepted, saying it no longer suspends, has its begin refused and the
// request answered in one transaction, the workspace running on with nothing outstanding and why
// recorded, so every later request may go ahead; a suspend asked again forgets why.
func TestASuspendItsHostCanNoLongerCarryOutIsAnswered(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a)
	ws, _ := runningWorkspace(t, a, publishedGolden(t, a, epoch), "host-cannot")

	if err := a.RequestWorkspace(t.Context(), ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace suspend: %v", err)
	}

	reregisterSuspends(t, a, false)

	if _, err := a.BeginSuspend(t.Context(), ws.ID, wsOf(t, a, ws.ID).Epoch); !errors.Is(err, ErrHostCannot) {
		t.Fatalf("a suspend begun on a host that no longer suspends answered %v, want ErrHostCannot", err)
	}

	got := wsOf(t, a, ws.ID)
	if got.State != workspace.StateRunning || got.Request != workspace.RequestNone ||
		got.SuspendRefusal != workspace.SuspendHostCannot {
		t.Fatalf("the workspace is %s with request %q and refusal %q, want running with none outstanding and %q",
			got.State, got.Request, got.SuspendRefusal, workspace.SuspendHostCannot)
	}

	if gens, err := a.Generations(t.Context(), ws.ID); err != nil || len(gens) != 0 {
		t.Fatalf("the answered suspend left %d generations (%v)", len(gens), err)
	}

	// NOTHING OUTSTANDING HOLDS A LATER REQUEST: its owner's removal without discard is taken.
	if err := a.RequestRemoval(t.Context(), ws.ID, "octocat", true); err != nil {
		t.Fatalf("a removal after the answered suspend = %v, want taken", err)
	}

	if err := a.RequestWorkspace(t.Context(), ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("lift the removal's guard: %v", err)
	}

	// ASKED AGAIN ONCE THE HOST SUSPENDS, THE OLD REFUSAL IS FORGOTTEN.
	ws2, _ := runningWorkspace(t, a, publishedGolden(t, a, reregisterSuspends(t, a, true)), "asked-again")

	if err := a.answerSuspendForTest(t, ws2.ID); err != nil {
		t.Fatal(err)
	}

	if err := a.RequestWorkspace(t.Context(), ws2.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace suspend again: %v", err)
	}

	if got := wsOf(t, a, ws2.ID); got.SuspendRefusal != "" || got.Request != workspace.RequestSuspend {
		t.Fatalf("a suspend asked again left refusal %q and request %q", got.SuspendRefusal, got.Request)
	}
}

// answerSuspendForTest asks a suspend of id and answers it as its host no longer suspending would, so
// a refusal is recorded on it.
func (a *Allocator) answerSuspendForTest(t *testing.T, id string) error {
	t.Helper()

	if err := a.RequestWorkspace(t.Context(), id, workspace.RequestSuspend, "octocat"); err != nil {
		return err
	}

	reregisterSuspends(t, a, false)

	if _, err := a.BeginSuspend(t.Context(), id, wsOf(t, a, id).Epoch); !errors.Is(err, ErrHostCannot) {
		t.Fatalf("BeginSuspend = %v, want ErrHostCannot", err)
	}

	if got := wsOf(t, a, id); got.SuspendRefusal != workspace.SuspendHostCannot {
		t.Fatalf("the refusal recorded is %q", got.SuspendRefusal)
	}

	reregisterSuspends(t, a, true)

	return nil
}

// A HOST OUT OF CONTACT HOLDS A SUSPEND, never answers it: it may say otherwise when it is back.
func TestASuspendWhoseHostIsOutOfContactIsHeld(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a)
	ws, _ := runningWorkspace(t, a, publishedGolden(t, a, epoch), "out-of-contact")

	if err := a.RequestWorkspace(t.Context(), ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace suspend: %v", err)
	}

	current := reregisterSuspends(t, a, true)
	if err := a.NodeGone(t.Context(), wsHost, current); err != nil {
		t.Fatalf("NodeGone: %v", err)
	}

	if _, err := a.BeginSuspend(t.Context(), ws.ID, wsOf(t, a, ws.ID).Epoch); err == nil || errors.Is(err, ErrHostCannot) {
		t.Fatalf("a suspend begun with its host out of contact answered %v, want held", err)
	}

	if got := wsOf(t, a, ws.ID); got.Request != workspace.RequestSuspend || got.SuspendRefusal != "" {
		t.Fatalf("a suspend held for its host is request %q, refusal %q", got.Request, got.SuspendRefusal)
	}
}
