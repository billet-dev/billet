package app

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// runningBuilder records a golden build whose builder runs on ctlNode, not yet captured.
func runningBuilder(t *testing.T, a *alloc.Allocator) (workspace.Golden, workspace.Compute) {
	t.Helper()

	ctx := t.Context()

	g, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 7777, Image: "img@g1", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, "inc-1")
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if _, err := a.MarkComputeRunning(ctx, b.ID, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	return g, b
}

// builderPasses runs n passes of ctl over a, counting the builder's destroys and finds asked.
func builderPasses(t *testing.T, ctl *workspacectl.Controller, wire *scriptedWire, n int) (destroys, finds int) {
	t.Helper()

	for range n {
		if err := ctl.Pass(context.WithoutCancel(t.Context())); err != nil {
			t.Logf("the pass reported: %v", err)
		}
	}

	wire.mu.Lock()
	defer wire.mu.Unlock()

	for i := range wire.asked {
		switch wire.asked[i].Kind {
		case nodeapi.CommandWorkspaceDestroy:
			destroys++
		case nodeapi.CommandWorkspaceFind:
			finds++
		}
	}

	return destroys, finds
}

// A GOLDEN BUILDER PROVED ENDED BEFORE ITS CAPTURE FAILS ITS BUILD (#1801), and is stopped and
// released on its teardown's proof, rather than its golden building for ever on a capture that fails;
// failed at once, even while its stop is only requested and no teardown has proved anything.
func TestAGoldenWhoseBuilderEndedFails(t *testing.T) {
	t.Parallel()

	for name, unproved := range map[string]bool{"its stop proved": false, "its stop only requested": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			ctl, a, wire := controllerOver(t)
			g, b := runningBuilder(t, a)

			wire.mu.Lock()
			wire.found, wire.running, wire.ended = true, false, true
			wire.stopUnproved = unproved
			wire.mu.Unlock()

			destroys, _ := builderPasses(t, ctl, wire, 3)

			got, err := a.Golden(ctx, g.ID)
			if err != nil || got.State != workspace.GoldenFailed || !strings.Contains(got.Detail, "ended by itself") {
				t.Fatalf("a golden whose builder ended is %s (%q, %v), want failed for its builder's end", got.State,
					got.Detail, err)
			}

			if destroys == 0 {
				t.Error("the ended builder was never stopped")
			}

			want := workspace.PhaseGone
			if unproved {
				want = workspace.PhaseStopping
			}

			if c, err := a.WorkspaceCompute(ctx, b.ID); err != nil || c.Phase != want {
				t.Errorf("the ended builder's compute is %s (%v), want %s", c.Phase, err, want)
			}
		})
	}
}

// A LAMBDA MICROVM GOLDEN WHOSE IMAGE DID NOT BUILD SAYS SO (#2452), and where its causes are listed:
// its builder is no VMM, and its host reads no reason it may tell (#2459).
func TestAMicroVMGoldenWhoseImageFailedPointsAtItsCauses(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire, db, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}})
	g, b := runningBuilder(t, a)

	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspace_computes SET provider = ? WHERE id = ?`,
			string(config.ProviderLambdaMicroVM), b.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	wire.mu.Lock()
	wire.found, wire.running, wire.ended = true, false, true
	wire.mu.Unlock()

	builderPasses(t, ctl, wire, 1)

	got, err := a.Golden(ctx, g.ID)
	if err != nil || got.State != workspace.GoldenFailed || !strings.HasPrefix(got.Detail, "its image did not build") ||
		!strings.HasSuffix(got.Detail, "/deploying/aws-lambda-microvm.html#when-an-image-does-not-build") {
		t.Errorf("a MicroVM golden whose image failed is %s (%q, %v), want it said as that, with where to read",
			got.State, got.Detail, err)
	}
}

// A BUILDER NOT PROVED ENDED KEEPS ITS BUILD (#1801): one found not running but not proved ended (a
// paused VMM, which a capture leaves), and one whose host speaks no word of an end, each said ended.
func TestAGoldenBuilderNotProvedEndedKeepsItsBuild(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		ended bool
		wire  int
	}{
		"found, not running, not ended": {wire: nodeapi.VersionVMMEnded},
		"said ended below the wire":     {ended: true, wire: nodeapi.VersionVMMEnded - 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			ctl, a, wire := controllerOver(t)
			g, b := runningBuilder(t, a)

			wire.mu.Lock()
			wire.found, wire.running, wire.ended = true, false, tc.ended
			wire.wires = map[string]int{ctlNode: tc.wire}
			wire.mu.Unlock()

			destroys, finds := builderPasses(t, ctl, wire, 3)

			// THE HOST WAS ASKED, so a build kept is a find read, not one never made.
			if finds == 0 {
				t.Fatal("the builder's host was never asked whether it runs")
			}

			if got, err := a.Golden(ctx, g.ID); err != nil || got.State != workspace.GoldenBuilding {
				t.Errorf("the golden is %s (%v), want still building", got.State, err)
			}

			if destroys != 0 {
				t.Errorf("a builder not proved ended was stopped %d times", destroys)
			}

			if c, err := a.WorkspaceCompute(ctx, b.ID); err != nil || c.Phase != workspace.PhaseRunning {
				t.Errorf("the builder is %s (%v), want running", c.Phase, err)
			}
		})
	}
}
