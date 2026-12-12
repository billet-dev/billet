package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// reregisterSuspends registers the workspace host again, running workspaces and saying whether it
// suspends.
func reregisterSuspends(t *testing.T, a *Allocator, suspends bool) int64 {
	t.Helper()

	return reregisterHost(t, a, true, suspends, WorkspaceWireVersion)
}

// reregisterHost registers the workspace host again at wire, saying whether it runs workspaces and
// whether it suspends them.
func reregisterHost(t *testing.T, a *Allocator, runs, suspends bool, wire int) int64 {
	t.Helper()

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = wire, wire
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = runs, true, wsStore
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

	answerSuspendForTest(t, a, ws2.ID)

	// A REMOVAL ASKED SINCE KEEPS WHY THE SUSPEND WAS ANSWERED; only a suspend asked again forgets it.
	if err := a.RequestRemoval(t.Context(), ws2.ID, "octocat", true); err != nil {
		t.Fatalf("RequestRemoval: %v", err)
	}

	if got := wsOf(t, a, ws2.ID); got.SuspendRefusal != workspace.SuspendHostCannot {
		t.Fatalf("a removal asked since left the suspend's refusal %q", got.SuspendRefusal)
	}

	if err := a.RefuseRemoval(t.Context(), ws2.ID, wsOf(t, a, ws2.ID).Epoch, workspace.RemovalUnsaved); err != nil {
		t.Fatalf("RefuseRemoval: %v", err)
	}

	if err := a.RequestWorkspace(t.Context(), ws2.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace suspend again: %v", err)
	}

	if got := wsOf(t, a, ws2.ID); got.SuspendRefusal != "" || got.Request != workspace.RequestSuspend {
		t.Fatalf("a suspend asked again left refusal %q and request %q", got.SuspendRefusal, got.Request)
	}
}

// answerSuspendForTest asks a suspend of id and answers it as its host no longer suspending would, so
// a refusal is recorded on it, then registers the host suspending again.
func answerSuspendForTest(t *testing.T, a *Allocator, id string) {
	t.Helper()

	if err := a.RequestWorkspace(t.Context(), id, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace suspend: %v", err)
	}

	reregisterSuspends(t, a, false)

	if _, err := a.BeginSuspend(t.Context(), id, wsOf(t, a, id).Epoch); !errors.Is(err, ErrHostCannot) {
		t.Fatalf("BeginSuspend = %v, want ErrHostCannot", err)
	}

	if got := wsOf(t, a, id); got.SuspendRefusal != workspace.SuspendHostCannot {
		t.Fatalf("the refusal recorded is %q", got.SuspendRefusal)
	}

	reregisterSuspends(t, a, true)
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

	if _, err := a.BeginSuspend(t.Context(), ws.ID, wsOf(t, a, ws.ID).Epoch); !errors.Is(err, ErrWorkspaceRefused) ||
		errors.Is(err, ErrHostCannot) || !strings.Contains(err.Error(), "not in contact") {
		t.Fatalf("a suspend begun with its host out of contact answered %v, want held for its contact", err)
	}

	if got := wsOf(t, a, ws.ID); got.State != workspace.StateRunning || got.Request != workspace.RequestSuspend ||
		got.SuspendRefusal != "" {
		t.Fatalf("a suspend held for its host is %s, request %q, refusal %q", got.State, got.Request,
			got.SuspendRefusal)
	}
}

// A HOST THAT RUNS NO WORKSPACES NOW HOLDS A SUSPEND, never answers it (#1430): a node not ready yet
// registers so, and again once it is ready, so it cannot say it does not suspend.
func TestASuspendWhoseHostRunsNoWorkspacesNowIsHeld(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a)
	ws, _ := runningWorkspace(t, a, publishedGolden(t, a, epoch), "not-ready")

	if err := a.RequestWorkspace(t.Context(), ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace suspend: %v", err)
	}

	reregisterHost(t, a, false, false, WorkspaceWireVersion)

	if _, err := a.BeginSuspend(t.Context(), ws.ID, wsOf(t, a, ws.ID).Epoch); !errors.Is(err, ErrWorkspaceRefused) ||
		errors.Is(err, ErrHostCannot) || !strings.Contains(err.Error(), "runs no workspaces now") {
		t.Fatalf("a suspend begun on a host running no workspaces = %v, want held saying it cannot say", err)
	}

	if got := wsOf(t, a, ws.ID); got.Request != workspace.RequestSuspend || got.SuspendRefusal != "" {
		t.Fatalf("a suspend on a host not ready is request %q, refusal %q, want held", got.Request,
			got.SuspendRefusal)
	}

	// READY AGAIN, IT IS BEGUN.
	reregisterSuspends(t, a, true)

	if _, err := a.BeginSuspend(t.Context(), ws.ID, wsOf(t, a, ws.ID).Epoch); err != nil {
		t.Fatalf("a suspend begun once its host is ready = %v", err)
	}
}

// A SUSPEND ENDING ITS HOLDERS ON A HOST THAT SUSPENDS BELOW THAT WIRE IS ANSWERED SAYING SO (#1430).
func TestASuspendEndingItsHoldersBelowItsWireIsAnsweredSayingSo(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	keyed(t, a)
	held := reregisterHost(t, a, true, true, SuspendHoldersWireVersion)

	ws, _ := runningWorkspace(t, a, publishedGolden(t, a, held), "end-holders")

	if err := a.RequestSuspend(t.Context(), ws.ID, "octocat", true); err != nil {
		t.Fatalf("RequestSuspend ending holders: %v", err)
	}

	reregisterHost(t, a, true, true, WorkspaceWireVersion)

	if _, err := a.BeginSuspend(t.Context(), ws.ID, wsOf(t, a, ws.ID).Epoch); !errors.Is(err, ErrHostCannot) {
		t.Fatalf("BeginSuspend = %v, want ErrHostCannot", err)
	}

	if got := wsOf(t, a, ws.ID); got.Request != workspace.RequestNone ||
		got.SuspendRefusal != workspace.SuspendHostCannotEndHolders {
		t.Fatalf("the suspend is request %q, refusal %q, want answered %q", got.Request, got.SuspendRefusal,
			workspace.SuspendHostCannotEndHolders)
	}
}

// A SUSPEND ENDING ITS HOLDERS ON A HOST BELOW EVEN A PLAIN SUSPEND'S WIRE IS ANSWERED AS ONE IT CANNOT
// SUSPEND AT ALL, never told to suspend without ending them.
func TestASuspendEndingItsHoldersBelowAPlainSuspendsWireIsAnsweredHostCannot(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	keyed(t, a)

	held := reregisterHost(t, a, true, true, SuspendHoldersWireVersion)
	ws, _ := runningWorkspace(t, a, publishedGolden(t, a, held), "below-plain")

	if err := a.RequestSuspend(t.Context(), ws.ID, "octocat", true); err != nil {
		t.Fatalf("RequestSuspend ending holders: %v", err)
	}

	reregisterHost(t, a, true, true, int(suspendWire(false))-1)

	if _, err := a.BeginSuspend(t.Context(), ws.ID, wsOf(t, a, ws.ID).Epoch); !errors.Is(err, ErrHostCannot) {
		t.Fatalf("BeginSuspend = %v, want ErrHostCannot", err)
	}

	if got := wsOf(t, a, ws.ID); got.SuspendRefusal != workspace.SuspendHostCannot {
		t.Fatalf("the suspend's refusal is %q, want %q", got.SuspendRefusal, workspace.SuspendHostCannot)
	}
}

// AN ANSWERED SUSPEND FORGETS AN EARLIER SUSPENSION'S HOLDERS, so only why it was answered is said.
func TestAnAnsweredSuspendForgetsEarlierHolders(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a)
	ws, _ := runningWorkspace(t, a, publishedGolden(t, a, epoch), "earlier-holders")

	if err := a.RequestWorkspace(t.Context(), ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace suspend: %v", err)
	}

	gen, err := a.BeginSuspend(t.Context(), ws.ID, wsOf(t, a, ws.ID).Epoch)
	if err != nil {
		t.Fatalf("BeginSuspend: %v", err)
	}

	holders := heldBy(41)
	if err := a.AbortSuspendHeld(t.Context(), ws.ID, wsOf(t, a, ws.ID).Epoch, gen.ID, true, "refused",
		&holders); err != nil {
		t.Fatalf("AbortSuspendHeld: %v", err)
	}

	if got := wsOf(t, a, ws.ID); got.SuspendHolders == nil {
		t.Fatal("the refused suspension recorded no holders, so this proves nothing")
	}

	answerSuspendForTest(t, a, ws.ID)

	if got := wsOf(t, a, ws.ID); got.SuspendHolders != nil || got.SuspendEnded != nil {
		t.Fatalf("an answered suspend left an earlier suspension's holders %v, ended %v", got.SuspendHolders,
			got.SuspendEnded)
	}
}
