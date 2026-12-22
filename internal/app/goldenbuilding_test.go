package app

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// A BROWSER GOLDEN STILL BUILDING IS NO FAILED PASS (#2435): where its backend builds an image, its
// node is asked whether it still builds before it is asked to capture. "Not yet" fails no pass, asks
// no capture, and is said at once and again ten minutes on; held, unfit and an answer that says
// neither go on to the capture, whose own refusal is the pass's error; and a node below the wire that
// carries the question, and a Firecracker builder, are asked their capture alone, as before.
func TestABrowserGoldenStillBuildingIsNoFailedPass(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		provider config.ProviderKind
		speaks   int
		hold     *nodeapi.GoldenHold
		waits    bool
		asks     bool
	}{
		"still building": {provider: config.ProviderLambdaMicroVM, speaks: nodeapi.VersionApplicationStarts,
			hold: &nodeapi.GoldenHold{State: nodeapi.HoldNotYet}, waits: true, asks: true},
		"built": {provider: config.ProviderLambdaMicroVM, speaks: nodeapi.VersionApplicationStarts,
			hold: &nodeapi.GoldenHold{State: nodeapi.HoldHeld}, asks: true},
		"failed": {provider: config.ProviderLambdaMicroVM, speaks: nodeapi.VersionApplicationStarts,
			hold: &nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitGuest}, asks: true},
		"an answer that says neither": {provider: config.ProviderLambdaMicroVM,
			speaks: nodeapi.VersionApplicationStarts, asks: true},
		"below the wire": {provider: config.ProviderLambdaMicroVM, speaks: nodeapi.VersionApplicationStarts - 1,
			hold: &nodeapi.GoldenHold{State: nodeapi.HoldNotYet}},
		"on Firecracker": {provider: config.ProviderFirecracker, speaks: nodeapi.VersionApplicationStarts,
			hold: &nodeapi.GoldenHold{State: nodeapi.HoldNotYet}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var logged bytes.Buffer

			clock := newTestClock()
			ctl, a, wire, _, _ := controllerLogging(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"}},
				slog.New(slog.NewTextHandler(&logged, nil)), workspacectl.WithClock(clock.now))
			ctx := t.Context()

			epoch, err := a.RegisterNode(ctx, alloc.NodeRegistration{
				Name: ctlNode, Provider: c.provider, VCPU: 16, Memory: 64 * config.GiB,
				WireMin: nodeapi.MinVersion, WireMax: nodeapi.Version, WireVersion: nodeapi.Version,
				RunsWorkspaces: c.provider == config.ProviderFirecracker, BuildsGoldens: true, GoldenStore: ctlStore,
				RunsBrowsers: true,
			})
			if err != nil {
				t.Fatalf("RegisterNode: %v", err)
			}

			g, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{Kind: workspace.GoldenBrowser,
				Image: "img@g1", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test"})
			if err != nil {
				t.Fatalf("RequestGoldenBuild: %v", err)
			}

			launched, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, "inc-1")
			if err != nil {
				t.Fatalf("MarkComputeLaunching: %v", err)
			}

			if _, err = a.MarkComputeRunning(ctx, b.ID, launched); err != nil {
				t.Fatalf("MarkComputeRunning: %v", err)
			}

			// EVERY CAPTURE IS REFUSED, so a pass that asks one fails for it.
			wire.mu.Lock()
			wire.epoch, wire.hold, wire.captureFails = epoch, c.hold, true
			wire.wires = map[string]int{ctlNode: c.speaks}
			wire.mu.Unlock()

			for pass := range 3 {
				err := ctl.Pass(ctx)
				if failed := err != nil && strings.Contains(err.Error(), "capture of "+b.ID); failed == c.waits {
					t.Errorf("pass %d answered %v, want the capture's refusal in it: %v", pass, err, !c.waits)
				}

				if c.waits && err != nil {
					t.Errorf("pass %d of a golden still building failed: %v", pass, err)
				}
			}

			if captures := wire.count(nodeapi.CommandGoldenCapture); (captures == 0) != c.waits {
				t.Errorf("its capture was asked %d times, want none only while it builds", captures)
			}

			if polls := wire.count(nodeapi.CommandGoldenHeld); (polls == 3) != c.asks || (polls == 0) == c.asks {
				t.Errorf("its node was asked %d times whether it still builds, want every pass: %v", polls, c.asks)
			}

			back, err := a.Golden(ctx, g.ID)
			if err != nil || back.State != workspace.GoldenBuilding {
				t.Fatalf("the golden is %s (%q), %v; want it still building", back.State, back.Detail, err)
			}

			said := func() int { return strings.Count(logged.String(), "still building") }

			if want := map[bool]int{true: 1}[c.waits]; said() != want {
				t.Errorf("three passes said it still builds %d times, want %d:\n%s", said(), want, logged.String())
			}

			if !c.waits {
				return
			}

			// SAID AGAIN TEN MINUTES ON, not a second sooner.
			for _, step := range []struct {
				by   time.Duration
				want int
			}{{10*time.Minute - time.Second, 1}, {time.Second, 2}} {
				clock.advance(step.by)
				passes(t, ctl, 1)

				if said() != step.want {
					t.Errorf("after %s more it was said %d times, want %d", step.by, said(), step.want)
				}
			}

			// BUILT, it is captured by the next pass, never held back by what was said before.
			wire.mu.Lock()
			wire.hold = &nodeapi.GoldenHold{State: nodeapi.HoldHeld}
			wire.mu.Unlock()
			passes(t, ctl, 1)

			if wire.count(nodeapi.CommandGoldenCapture) != 1 {
				t.Errorf("a golden built since was asked its capture %d times, want once",
					wire.count(nodeapi.CommandGoldenCapture))
			}
		})
	}
}
