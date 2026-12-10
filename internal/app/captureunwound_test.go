package app

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// A CAPTURE THAT CAN NEVER BE MADE FAILS ITS GOLDEN, ONLY ON THE WORD OF A PROCESS THAT SAYS IT
// (#1434): an earlier capture paused the build's guest and published nothing, so asking again
// changes nothing, and the golden fails saying so; a process below the wire that says it is asked
// again, as before, and its golden keeps building.
func TestACaptureThatCanNeverBeMadeFailsItsGolden(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		speaks int
		fails  bool
	}{
		"at the wire that says it": {nodeapi.VersionCaptureUnwound, true},
		"below it":                 {nodeapi.VersionCaptureUnwound - 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctl, a, wire := controllerOver(t)
			ctx := t.Context()

			g, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
				Scope: "acme/web", RepositoryID: 7777, Image: "img@g1", VCPU: 2, Memory: 4 * config.GiB,
				RequestedBy: "test",
			})
			if err != nil {
				t.Fatalf("RequestGoldenBuild: %v", err)
			}

			epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, "inc-1")
			if err != nil {
				t.Fatalf("MarkComputeLaunching: %v", err)
			}

			if _, err = a.MarkComputeRunning(ctx, b.ID, epoch); err != nil {
				t.Fatalf("MarkComputeRunning: %v", err)
			}

			wire.mu.Lock()
			wire.unwound = true
			wire.wires = map[string]int{ctlNode: c.speaks}
			wire.mu.Unlock()

			passes(t, ctl, 3)

			back, err := a.Golden(ctx, g.ID)
			if err != nil {
				t.Fatal(err)
			}

			switch {
			case c.fails && (back.State != workspace.GoldenFailed ||
				!strings.Contains(back.Detail, "paused its builder's guest and published nothing")):
				t.Errorf("the golden is %s (%q), want it failed saying its capture can never be made",
					back.State, back.Detail)
			case !c.fails && back.State != workspace.GoldenBuilding:
				t.Errorf("the golden is %s (%q) on a process below the wire, want it still building",
					back.State, back.Detail)
			case !c.fails && wire.count(nodeapi.CommandGoldenCapture) < 2:
				t.Errorf("a process below the wire was asked to capture %d times, want it asked again",
					wire.count(nodeapi.CommandGoldenCapture))
			}
		})
	}
}
