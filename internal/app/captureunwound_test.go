package app

import (
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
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

// A CAPTURE WHOSE GUEST IS STILL UNFIT AT ITS HOLD FAILS ITS GOLDEN, ONLY ON THE WORD OF A PROCESS
// THAT SAYS IT (#2157): asked again every half minute, it builds on until it is still unfit two
// minutes after it first was, measured from its first unfit answer, never its last, and an error
// between begins nothing again; it then fails with the hold's closed reason, a word the plane does
// not know or one its node decides read as the guest's own. A capture that published beside it is
// never failed, and a process below the wire that says it is asked again as before.
func TestACaptureWhoseGuestIsStillUnfitFailsItsGolden(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		speaks    int
		reason    string
		errorAt60 bool
		captures  bool
		fails     string
	}{
		"at the wire that says it":  {speaks: nodeapi.VersionCaptureUnfit, reason: nodeapi.UnfitWarm, fails: "refused at its hold: warm"},
		"a reason it does not know": {speaks: nodeapi.VersionCaptureUnfit, reason: "<script>", fails: "refused at its hold: guest"},
		"a reason its node decides": {speaks: nodeapi.VersionCaptureUnfit, reason: nodeapi.UnfitEgressUnrestored,
			fails: "refused at its hold: guest"},
		"an error between": {speaks: nodeapi.VersionCaptureUnfit, reason: nodeapi.UnfitWarm, errorAt60: true,
			fails: "refused at its hold: warm"},
		"a capture that published beside it": {speaks: nodeapi.VersionCaptureUnfit, reason: nodeapi.UnfitWarm, captures: true},
		"below it":                           {speaks: nodeapi.VersionCaptureUnfit - 1, reason: nodeapi.UnfitWarm},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clock := newTestClock()
			ctl, a, wire := controllerOver(t, workspacectl.WithClock(clock.now))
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

			unfit := func(reason string) {
				wire.mu.Lock()
				wire.unfit = reason
				wire.mu.Unlock()
			}

			state := func() workspace.Golden {
				back, err := a.Golden(ctx, g.ID)
				if err != nil {
					t.Fatal(err)
				}

				return back
			}

			wire.mu.Lock()
			wire.wires = map[string]int{ctlNode: c.speaks}
			wire.captures = c.captures
			wire.mu.Unlock()
			unfit(c.reason)

			// EVERY HALF MINUTE TO 119 S AFTER ITS FIRST UNFIT ANSWER, nothing fails.
			passes(t, ctl, 1)

			erred := false

			for i, step := range []time.Duration{30 * time.Second, 30 * time.Second, 30 * time.Second, 29 * time.Second} {
				clock.advance(step)

				// AT 60 S, A CAPTURE ITS NODE FAILED, then unfit again.
				if c.errorAt60 && i == 1 {
					before := wire.count(nodeapi.CommandGoldenCapture)

					wire.mu.Lock()
					wire.captureFails = true
					wire.mu.Unlock()
					passes(t, ctl, 1)
					wire.mu.Lock()
					wire.captureFails = false
					wire.mu.Unlock()

					erred = wire.count(nodeapi.CommandGoldenCapture) > before
				}

				passes(t, ctl, 1)

				if back := state(); back.State == workspace.GoldenFailed {
					t.Fatalf("the golden failed (%q) within the grace", back.Detail)
				}
			}

			if c.errorAt60 && !erred {
				t.Fatal("no capture was failed between the unfit answers")
			}

			asked := wire.count(nodeapi.CommandGoldenCapture)

			clock.advance(2 * time.Second)
			passes(t, ctl, 1)

			back := state()

			switch {
			case c.fails != "" && (back.State != workspace.GoldenFailed || !strings.Contains(back.Detail, c.fails) ||
				strings.Contains(back.Detail, "<script>")):
				t.Errorf("the golden is %s (%q) 121 s after its first unfit answer, want it failed saying %q",
					back.State, back.Detail, c.fails)
			case c.captures && (back.State == workspace.GoldenFailed || back.State == workspace.GoldenBuilding):
				t.Errorf("a golden whose capture published is %s (%q), want it past building", back.State, back.Detail)
			case c.fails == "" && !c.captures && back.State != workspace.GoldenBuilding:
				t.Errorf("the golden is %s (%q), want it still building", back.State, back.Detail)
			case c.fails == "" && !c.captures && wire.count(nodeapi.CommandGoldenCapture) <= asked:
				t.Errorf("a golden still building was asked to capture %d times after %d, want it asked again",
					wire.count(nodeapi.CommandGoldenCapture), asked)
			}
		})
	}
}
