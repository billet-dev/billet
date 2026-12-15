package app

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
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

// A CAPTURE WHOSE GUEST ANSWERED UNFIT AT ITS HOLD FAILS ITS GOLDEN, ONLY ON THE WORD OF A PROCESS
// THAT SAYS IT (#2157): asking again changes nothing, so the golden fails with the hold's closed
// reason, a word the plane does not know read as the guest's own; a process below the wire that
// says it is asked again, as before, and its golden keeps building.
func TestACaptureWhoseGuestIsUnfitFailsItsGolden(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		speaks int
		reason string
		fails  string
	}{
		"at the wire that says it":  {nodeapi.VersionCaptureUnfit, nodeapi.UnfitWarm, "refused at its hold: warm"},
		"a reason it does not know": {nodeapi.VersionCaptureUnfit, "<script>", "refused at its hold: guest"},
		"below it":                  {nodeapi.VersionCaptureUnfit - 1, nodeapi.UnfitWarm, ""},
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
			wire.unfit = c.reason
			wire.wires = map[string]int{ctlNode: c.speaks}
			wire.mu.Unlock()

			passes(t, ctl, 3)

			back, err := a.Golden(ctx, g.ID)
			if err != nil {
				t.Fatal(err)
			}

			switch {
			case c.fails != "" && (back.State != workspace.GoldenFailed || !strings.Contains(back.Detail, c.fails) ||
				strings.Contains(back.Detail, "<script>")):
				t.Errorf("the golden is %s (%q), want it failed saying %q", back.State, back.Detail, c.fails)
			case c.fails == "" && back.State != workspace.GoldenBuilding:
				t.Errorf("the golden is %s (%q) on a process below the wire, want it still building",
					back.State, back.Detail)
			case c.fails == "" && wire.count(nodeapi.CommandGoldenCapture) < 2:
				t.Errorf("a process below the wire was asked to capture %d times, want it asked again",
					wire.count(nodeapi.CommandGoldenCapture))
			}
		})
	}
}
