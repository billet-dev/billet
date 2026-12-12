package app

import (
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
func lostLaunchController(t *testing.T) (*workspacectl.Controller, *alloc.Allocator, *scriptedWire, *fakeHomes,
	*config.WorkspacesConfig,
) {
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

	return ctl, a, wire, homes, cfg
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

			ctl, a, wire, homes, cfg := lostLaunchController(t)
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
			wire.found, wire.running = tc.found, tc.running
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
			}
		})
	}
}

// ONCE ITS REFUSAL PASSES, A HELD START IS SENT AGAIN: an operator who widens the network again
// lets the start a lost answer left go on, and its next refusal is said again.
func TestAHeldLostLaunchIsSentAgainOnceItsRefusalPasses(t *testing.T) {
	t.Parallel()

	ctl, a, wire, _, cfg := lostLaunchController(t)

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

	cfg.Network.Egress.Allow = []string{"example.com"}

	passes(t, ctl, 1)

	if got := wire.count(nodeapi.CommandWorkspaceLaunch) - launches; got != 1 {
		t.Fatalf("once its network was covered again, the held start was sent %d times, want once", got)
	}

	if got, err := a.WorkspaceCompute(t.Context(), workspaceRow(t, a, ws.ID).CurrentCompute); err != nil ||
		got.Phase == workspace.PhaseGone {
		t.Fatalf("the start sent again is %s (%v)", got.Phase, err)
	}
}

// A START NO HOST WAS EVER HANDED IS STILL REFUSED AT ONCE on the same refusals: nothing ran, and
// nothing is asked.
func TestAStartNeverSentIsRefusedAtOnce(t *testing.T) {
	t.Parallel()

	ctl, a, wire, _, cfg := lostLaunchController(t)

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
