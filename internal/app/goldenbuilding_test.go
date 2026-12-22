package app

import (
	"bytes"
	"errors"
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
// neither, or that its backend could not tell, go on to the capture, whose own refusal is the pass's
// error; an answer lost on the way, or a poll no process took, is the pass's
// error itself, with no capture asked behind it; and a node below the wire that
// carries the question, and a Firecracker builder, are asked their capture alone, as before.
func TestABrowserGoldenStillBuildingIsNoFailedPass(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		provider config.ProviderKind
		speaks   int
		hold     *nodeapi.GoldenHold
		waits    bool
		asks     bool
		refused  bool
		lost     error
		untaken  bool
	}{
		"still building": {provider: config.ProviderLambdaMicroVM, speaks: nodeapi.VersionApplicationStarts,
			hold: &nodeapi.GoldenHold{State: nodeapi.HoldNotYet}, waits: true, asks: true},
		"still building beside a developer": {provider: config.ProviderDevDocker,
			speaks: nodeapi.VersionApplicationStarts, hold: &nodeapi.GoldenHold{State: nodeapi.HoldNotYet},
			waits: true, asks: true},
		"its backend could not tell": {provider: config.ProviderLambdaMicroVM,
			speaks: nodeapi.VersionApplicationStarts, asks: true, refused: true},
		"its answer was lost": {provider: config.ProviderLambdaMicroVM,
			speaks: nodeapi.VersionApplicationStarts, asks: true, lost: errors.New("the poll's answer was lost")},
		"it was never taken": {provider: config.ProviderLambdaMicroVM,
			speaks: nodeapi.VersionApplicationStarts, asks: true, untaken: true},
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
			wire.heldRefused, wire.heldLost, wire.heldUntaken = c.refused, c.lost, c.untaken
			wire.wires = map[string]int{ctlNode: c.speaks}
			wire.mu.Unlock()

			captured := !c.waits && c.lost == nil && !c.untaken

			for pass := range 3 {
				err := ctl.Pass(ctx)
				if failed := err != nil && strings.Contains(err.Error(), "capture of "+b.ID); failed != captured {
					t.Errorf("pass %d answered %v, want the capture's refusal in it: %v", pass, err, captured)
				}

				if c.lost != nil && !errors.Is(err, c.lost) {
					t.Errorf("pass %d whose poll's answer was lost answered %v, want that", pass, err)
				}

				if c.untaken && (err == nil || !strings.Contains(err.Error(), "was not asked whether")) {
					t.Errorf("pass %d whose poll nothing took answered %v, want that said", pass, err)
				}

				if c.waits && err != nil {
					t.Errorf("pass %d of a golden still building failed: %v", pass, err)
				}
			}

			if captures := wire.count(nodeapi.CommandGoldenCapture); (captures != 0) != captured {
				t.Errorf("its capture was asked %d times, want some: %v", captures, captured)
			}

			if polls := wire.count(nodeapi.CommandGoldenHeld); (polls == 3) != c.asks || (polls == 0) == c.asks {
				t.Errorf("its node was asked %d times whether it still builds, want every pass: %v", polls, c.asks)
			}

			// OF THIS BUILD, to the process that runs it: a poll of anything else is never answered "not yet".
			wire.mu.Lock()
			for i, asked := range wire.asked {
				if asked.Kind != nodeapi.CommandGoldenHeld {
					continue
				}

				body, to := asked.Workspace, wire.askedDispatch[i]
				if body.Compute != b.ID || body.Provider != c.provider || body.Application != nil ||
					len(body.Deliveries) != 0 || wire.to[i] != ctlNode || to.Incarnation != "inc-1" ||
					to.Provider != c.provider || to.MinWire != nodeapi.VersionApplicationStarts {
					t.Errorf("the poll was %+v to %s as %+v, want build %s alone, of its own process",
						body, wire.to[i], to, b.ID)
				}
			}
			wire.mu.Unlock()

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
