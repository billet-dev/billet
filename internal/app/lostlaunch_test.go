package app

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// lostLaunchController is a controller whose node speaks this wire and attaches EFS homes, made
// by a fake that refuses on asking, under a configuration that allows one host, which a test
// narrows as an operator's restart would.
func lostLaunchController(t *testing.T) lostLaunch {
	t.Helper()

	clock := &tokenClock{t: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)}
	homes := &fakeHomes{clock: clock}

	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"example.com"}}}}

	ctl, a, wire, _, _ := controllerOnLedger(t, cfg, workspacectl.WithClock(clock.now), workspacectl.WithHomes(homes))

	registerAt(t, a, wire, nodeapi.Version)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.Version}
	wire.homes = []string{config.HomesEFS}
	wire.mu.Unlock()

	return lostLaunch{ctl: ctl, a: a, wire: wire, homes: homes, cfg: cfg, clock: clock}
}

// lostLaunch is what lostLaunchController makes.
type lostLaunch struct {
	ctl   *workspacectl.Controller
	a     *alloc.Allocator
	wire  *scriptedWire
	homes *fakeHomes
	cfg   *config.WorkspacesConfig
	clock *tokenClock
}

// A START WHOSE LAUNCH WAS SENT AND ITS ANSWER LOST IS NEVER STOPPED ON A REFUSAL ALONE (#1428):
// its guest may have run since and hold its owner's work, which a network the configuration no
// longer covers, or a home that can never be made, says nothing of. Its host is asked what it
// became: a VMM executing is held, launching, never sent again while the refusal holds, and asked
// again only at its pace; one not there is stopped, released on the host's proof.
func TestALostLaunchIsSettledByItsHostNotEndedOnARefusal(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		refusal        string
		found, running bool
		stops          int
		want           workspace.Phase
	}{
		{"its network no longer covered, its VMM running", "network", true, true, 0, workspace.PhaseLaunching},
		{"its network no longer covered, its VMM not there", "network", false, false, 1, workspace.PhaseGone},
		{"its home refused, its VMM running", "home", true, true, 0, workspace.PhaseLaunching},
		{"its home refused, its VMM not there", "home", false, false, 1, workspace.PhaseGone},
		// AN ANSWER THAT SAYS A VMM NOT FOUND IS RUNNING SAYS NOTHING: held, nothing stopped.
		{"a contradictory answer", "network", false, true, 0, workspace.PhaseLaunching},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := lostLaunchController(t)
			ctl, a, wire, homes, cfg, clock := h.ctl, h.a, h.wire, h.homes, h.cfg, h.clock
			ctx := t.Context()

			wire.mu.Lock()
			wire.loseLaunch = true
			wire.mu.Unlock()

			ws := createdWorkspace(t, ctl, a, "lost")
			passes(t, ctl, 1)

			ws = workspaceRow(t, a, ws.ID)

			if got, err := a.WorkspaceCompute(ctx, ws.CurrentCompute); err != nil || got.Phase != workspace.PhaseLaunching {
				t.Fatalf("the lost launch's compute is %s (%v), want launching", got.Phase, err)
			}

			switch tc.refusal {
			case "network":
				cfg.Network.Egress.Allow = []string{}
			case "home":
				homes.fail(workspacectl.ErrHomeRefused)
			}

			wire.mu.Lock()
			wire.found, wire.running, wire.foundBytes = tc.found, tc.running, 1<<35
			wire.mu.Unlock()

			stops := wire.count(nodeapi.CommandWorkspaceDestroy)
			finds := wire.count(nodeapi.CommandWorkspaceFind)
			launches := wire.count(nodeapi.CommandWorkspaceLaunch)

			passes(t, ctl, 1)

			if wire.count(nodeapi.CommandWorkspaceFind) == finds {
				t.Fatal("the lost launch's host was never asked what it became")
			}

			if got := wire.count(nodeapi.CommandWorkspaceDestroy) - stops; got != tc.stops {
				t.Fatalf("the lost launch was stopped %d times, want %d", got, tc.stops)
			}

			if got := wire.count(nodeapi.CommandWorkspaceLaunch); got != launches {
				t.Fatalf("the refused launch was sent again (%d launches)", got-launches)
			}

			if got, err := a.WorkspaceCompute(ctx, ws.CurrentCompute); err != nil || got.Phase != tc.want {
				t.Fatalf("the lost launch's compute is %s (%v), want %s", got.Phase, err, tc.want)
			}

			// A HOLD IS SAID ON THE WORKSPACE, where its owner and an operator read it: only a hold, a VMM
			// its host says runs, never a contradictory answer, which is asked again.
			held := tc.found && tc.running
			row := workspaceRow(t, a, ws.ID)
			if waiting, since := row.WaitingStart(); held != (waiting != "" && since != "") {
				t.Fatalf("the workspace says its start waits %q since %q, want it said only of a hold", waiting, since)
			} else if held && !strings.Contains(waiting, "it is held, never stopped") {
				t.Fatalf("the workspace says its start waits %q, want the hold said", waiting)
			}

			// A HELD START IS CHARGED THE CHECKOUT ITS FIND READ (#516): it may never be sent again.
			if held && row.VolumeBytes != 1<<35 {
				t.Fatalf("a held start is charged %d for its checkout, want what its find read, %d", row.VolumeBytes,
					1<<35)
			}

			// HELD, ITS HOST IS ASKED AT ITS PACE, never at every pass.
			if tc.want == workspace.PhaseLaunching {
				finds := wire.count(nodeapi.CommandWorkspaceFind)
				passes(t, ctl, 3)

				if got := wire.count(nodeapi.CommandWorkspaceFind) - finds; got != 0 {
					t.Errorf("a held start's host was asked %d more times within its pace", got)
				}

				if got := wire.count(nodeapi.CommandWorkspaceDestroy) - stops; got != 0 {
					t.Errorf("a held start was stopped %d times", got)
				}

				// PAST ITS PACE ITS HOST IS ASKED AGAIN, and a VMM that died meanwhile is stopped on the
				// host's word.
				wire.mu.Lock()
				wire.found, wire.running = false, false
				wire.mu.Unlock()

				clock.advance(time.Minute)
				passes(t, ctl, 1)

				if got := wire.count(nodeapi.CommandWorkspaceFind) - finds; got != 1 {
					t.Errorf("past its pace a held start's host was asked %d times, want once", got)
				}

				if got, err := a.WorkspaceCompute(ctx, ws.CurrentCompute); err != nil || got.Phase != workspace.PhaseGone {
					t.Errorf("a held start whose VMM died is %s (%v), want stopped", got.Phase, err)
				}
			}
		})
	}
}

// ONCE ITS REFUSAL PASSES, A HELD START IS SENT AGAIN: an operator who widens the network again
// lets the start a lost answer left go on, and its next refusal is said again.
func TestAHeldLostLaunchIsSentAgainOnceItsRefusalPasses(t *testing.T) {
	t.Parallel()

	h := lostLaunchController(t)
	ctl, a, wire, cfg, clock := h.ctl, h.a, h.wire, h.cfg, h.clock

	wire.mu.Lock()
	wire.loseLaunch = true
	wire.mu.Unlock()

	ws := createdWorkspace(t, ctl, a, "lost")
	passes(t, ctl, 1)

	cfg.Network.Egress.Allow = []string{}

	wire.mu.Lock()
	wire.found, wire.running = true, true
	wire.mu.Unlock()

	passes(t, ctl, 1)

	launches := wire.count(nodeapi.CommandWorkspaceLaunch)

	// HELD, AND SAID SO ON ITS WORKSPACE.
	if held := workspaceRow(t, a, ws.ID); held.StartWaiting == "" || held.StartWaitingSince == "" {
		t.Fatalf("a held start's workspace says it waits %q since %q, want its hold said", held.StartWaiting,
			held.StartWaitingSince)
	}

	cfg.Network.Egress.Allow = []string{"example.com"}

	// WITHIN ITS PACE IT WAITS, its whole start with it.
	passes(t, ctl, 1)

	if got := wire.count(nodeapi.CommandWorkspaceLaunch) - launches; got != 0 {
		t.Fatalf("a held start was sent %d times within its pace", got)
	}

	clock.advance(time.Minute)
	passes(t, ctl, 1)

	if got := wire.count(nodeapi.CommandWorkspaceLaunch) - launches; got != 1 {
		t.Fatalf("once its network was covered again, the held start was sent %d times, want once", got)
	}

	if got, err := a.WorkspaceCompute(t.Context(), workspaceRow(t, a, ws.ID).CurrentCompute); err != nil ||
		got.Phase == workspace.PhaseGone {
		t.Fatalf("the start sent again is %s (%v)", got.Phase, err)
	}

	// ITS REFUSAL PASSED, ITS HOLD IS NO LONGER SAID, though its start sent again was lost again.
	if got := workspaceRow(t, a, ws.ID); got.StartWaiting != "" {
		t.Fatalf("a start whose refusal passed still says it is held: %q", got.StartWaiting)
	}

	// AND IT RUNS ONCE ITS START IS ANSWERED.
	wire.mu.Lock()
	wire.loseLaunch = false
	wire.mu.Unlock()

	clock.advance(time.Minute)
	passes(t, ctl, 2)

	if got := workspaceRow(t, a, ws.ID); got.State != workspace.StateRunning || got.StartWaiting != "" {
		t.Fatalf("once its start ran the workspace is %s, still saying it waits %q", got.State, got.StartWaiting)
	}
}

// A START NO HOST WAS EVER HANDED IS STILL REFUSED AT ONCE on the same refusals: nothing ran, and
// nothing is asked.
func TestAStartNeverSentIsRefusedAtOnce(t *testing.T) {
	t.Parallel()

	h := lostLaunchController(t)
	ctl, a, wire, cfg := h.ctl, h.a, h.wire, h.cfg

	cfg.Network.Egress.Allow = []string{"example.com"}

	ws := createdWorkspace(t, ctl, a, "never")

	cfg.Network.Egress.Allow = []string{}

	finds := wire.count(nodeapi.CommandWorkspaceFind)
	passes(t, ctl, 1)

	if ws.CurrentCompute == "" {
		t.Fatal("the create recorded no compute")
	}

	if got, err := a.WorkspaceCompute(t.Context(), ws.CurrentCompute); err != nil ||
		got.Phase != workspace.PhaseRefused {
		t.Fatalf("a start never sent and refused is %s (%v), want refused", got.Phase, err)
	}

	if got := wire.count(nodeapi.CommandWorkspaceFind) - finds; got != 0 {
		t.Fatalf("a start never sent had its host asked %d times", got)
	}
}

// ITS OWNER MAY REMOVE A HELD START WITHOUT DISCARD (#1428): its guest may hold their work, so the
// removal is taken, and carried out only once its guest reports its checkout saved, as a running
// workspace's is; one unsaved is refused, and the start stays held. A start no host was handed has
// nothing to save, and is never removed so.
func TestAHeldLostLaunchIsRemovedOnlyOnceItsCheckoutIsSaved(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		unsaved bool
		want    workspace.State
	}{
		{"saved", false, workspace.StateDestroying},
		{"unsaved", true, workspace.StateCreating},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := lostLaunchController(t)
			ctl, a, wire, cfg := h.ctl, h.a, h.wire, h.cfg
			ctx := t.Context()

			wire.mu.Lock()
			wire.loseLaunch = true
			wire.mu.Unlock()

			ws := createdWorkspace(t, ctl, a, "held")
			passes(t, ctl, 1)

			cfg.Network.Egress.Allow = []string{}

			wire.mu.Lock()
			wire.found, wire.running = true, true

			if tc.unsaved {
				wire.removal = &nodeapi.WorkspaceResult{CheckoutUnsaved: true}
			}
			wire.mu.Unlock()

			passes(t, ctl, 1)

			if err := a.RequestRemoval(ctx, ws.ID, "octocat", true); err != nil {
				t.Fatalf("a held start's owner could not remove it without discard: %v", err)
			}

			saved := wire.count(nodeapi.CommandWorkspaceDestroySaved)
			passes(t, ctl, 1)

			if got := wire.count(nodeapi.CommandWorkspaceDestroySaved) - saved; got != 1 {
				t.Fatalf("the removal asked its node %d times to remove a saved checkout, want once", got)
			}

			got := workspaceRow(t, a, ws.ID)
			if got.State != tc.want {
				t.Fatalf("after its removal the held start's workspace is %s, want %s", got.State, tc.want)
			}

			if tc.unsaved {
				if got.GuardedRemoval() {
					t.Fatal("a removal refused for an unsaved checkout is still outstanding")
				}

				if got.RemovalRefusal != workspace.RemovalUnsaved {
					t.Fatalf("the removal was refused as %q, want %q", got.RemovalRefusal, workspace.RemovalUnsaved)
				}

				if c, err := a.WorkspaceCompute(ctx, ws.CurrentCompute); err != nil || c.Phase != workspace.PhaseLaunching {
					t.Fatalf("after a refused removal the held start is %s (%v), want held", c.Phase, err)
				}

				wire.mu.Lock()
				for _, c := range wire.asked {
					if c.Kind == nodeapi.CommandWorkspaceDestroy && c.Workspace.Compute == ws.CurrentCompute {
						t.Errorf("a held start whose removal was refused was destroyed")
					}
				}
				wire.mu.Unlock()

				return
			}

			if c, err := a.WorkspaceCompute(ctx, ws.CurrentCompute); err != nil || c.Phase != workspace.PhaseGone ||
				c.GoneProof != workspace.ProofTeardownStopped {
				t.Fatalf("after its saved removal the held start is %s on %q (%v), want gone on the node's stop",
					c.Phase, c.GoneProof, err)
			}
		})
	}

	// NEVER SENT: refused before it is recorded.
	h := lostLaunchController(t)
	ctl, a, cfg := h.ctl, h.a, h.cfg

	ws := createdWorkspace(t, ctl, a, "placed")
	cfg.Network.Egress.Allow = []string{}

	if err := a.RequestRemoval(t.Context(), ws.ID, "octocat", true); !errors.Is(err, alloc.ErrWorkspaceRefused) {
		t.Fatalf("a removal without discard of a start never sent = %v, want refused", err)
	}
}

// A START SENT WHOSE OWNER ASKED ITS REMOVAL WITHOUT DISCARD IS THE REMOVAL'S (#1428): a removal its
// node did not answer leaves nothing for the start's own path to do, so no start is sent again, no
// host asked and nothing stopped beside it, even once its refusal has passed and its pace with it.
func TestAGuardedRemovalOfASentStartIsLeftToTheRemoval(t *testing.T) {
	t.Parallel()

	h := lostLaunchController(t)
	ctl, a, wire, cfg, clock := h.ctl, h.a, h.wire, h.cfg, h.clock

	wire.mu.Lock()
	wire.loseLaunch = true
	wire.mu.Unlock()

	ws := createdWorkspace(t, ctl, a, "held")
	passes(t, ctl, 1)

	cfg.Network.Egress.Allow = []string{}

	wire.mu.Lock()
	wire.found, wire.running = true, true
	wire.mu.Unlock()

	passes(t, ctl, 1)

	if err := a.RequestRemoval(t.Context(), ws.ID, "octocat", true); err != nil {
		t.Fatalf("RequestRemoval: %v", err)
	}

	// ITS REFUSAL PASSES AND ITS PACE WITH IT, and its node fails the removal.
	cfg.Network.Egress.Allow = []string{"example.com"}
	clock.advance(time.Minute)

	wire.mu.Lock()
	wire.loseLaunch = false
	wire.removalFails = true
	wire.mu.Unlock()

	before := map[nodeapi.CommandKind]int{}
	for _, k := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceLaunch, nodeapi.CommandWorkspaceFind,
		nodeapi.CommandWorkspaceDestroy, nodeapi.CommandWorkspaceDestroySaved} {
		before[k] = wire.count(k)
	}

	passes(t, ctl, 2)

	if wire.count(nodeapi.CommandWorkspaceDestroySaved) == before[nodeapi.CommandWorkspaceDestroySaved] {
		t.Fatal("the removal was never asked of its node")
	}

	for _, k := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceLaunch, nodeapi.CommandWorkspaceFind,
		nodeapi.CommandWorkspaceDestroy} {
		if got := wire.count(k) - before[k]; got != 0 {
			t.Errorf("beside an outstanding removal without discard, its start's path asked %s %d times", k, got)
		}
	}

	// ANSWERED, THE REMOVAL IS CARRIED OUT.
	wire.mu.Lock()
	wire.removalFails = false
	wire.mu.Unlock()

	passes(t, ctl, 1)

	if got := workspaceRow(t, a, ws.ID); got.State != workspace.StateDestroying {
		t.Fatalf("once its node answered, the removal left the workspace %s, want destroying", got.State)
	}
}
