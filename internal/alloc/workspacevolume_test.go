package alloc

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// A REGISTRATION'S CHECKOUT SIZE IS RECORDED ONLY FROM A NODE THAT RUNS WORKSPACES (#516): one
// that runs none creates no checkout, and a size that is no size is none said.
func TestARegistrationsCheckoutSizeIsRecordedOnlyFromANodeThatRunsWorkspaces(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		reg    NodeRegistration
		wanted int64
	}{
		{"said by a node that runs workspaces", NodeRegistration{RunsWorkspaces: true, WorkspaceVolumeBytes: 1 << 35}, 1 << 35},
		{"said by a node that runs none", NodeRegistration{BuildsGoldens: true, RunsBrowsers: true,
			WorkspaceVolumeBytes: 1 << 35}, 0},
		{"negative", NodeRegistration{RunsWorkspaces: true, WorkspaceVolumeBytes: -1}, 0},
		{"not said", NodeRegistration{RunsWorkspaces: true}, 0},
	} {
		if got := recordedVolumeBytes(tc.reg); got != tc.wanted {
			t.Errorf("%s: recorded %d, want %d", tc.name, got, tc.wanted)
		}
	}
}

// A WORKSPACE'S CHECKOUT IS CHARGED ONLY THE SIZE ITS START READ IT AT, IN THE TRANSACTION THAT
// MARKS THAT START'S COMPUTE RUNNING (#516): nothing is charged before, a start that read none
// leaves what was recorded, a start fenced off records nothing, and a later read is what the
// checkout is.
func TestAWorkspaceIsChargedTheSizeItsStartReadItsCheckoutAt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	ws, c := createWorkspace(t, a, g, "read")

	if got := wsOf(t, a, ws.ID).VolumeBytes; got != 0 {
		t.Fatalf("a workspace not yet started is charged %d for its checkout", got)
	}

	launching, err := a.MarkComputeLaunching(ctx, c.ID, c.Epoch, wsHolder)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	// FENCED: a start answered on an epoch it no longer holds records nothing of what it read.
	if _, err := a.MarkComputeRunningWithCheckout(ctx, c.ID, launching-1, int64(48*config.GiB)); !errors.Is(err,
		ErrFenced) {
		t.Fatalf("a start on a stale epoch answered %v, want fenced", err)
	}

	if got := wsOf(t, a, ws.ID).VolumeBytes; got != 0 {
		t.Fatalf("a fenced start charged %d", got)
	}

	running, err := a.MarkComputeRunningWithCheckout(ctx, c.ID, launching, int64(48*config.GiB))
	if err != nil {
		t.Fatalf("MarkComputeRunningWithCheckout: %v", err)
	}

	if got, err := a.WorkspaceCompute(ctx, c.ID); err != nil || got.Phase != workspace.PhaseRunning {
		t.Fatalf("the compute is %+v (%v), want running", got, err)
	}

	if got := wsOf(t, a, ws.ID).VolumeBytes; got != int64(48*config.GiB) {
		t.Fatalf("a start that read its checkout at %d charged %d", 48*config.GiB, got)
	}

	// A START THAT READ NONE LEAVES WHAT WAS READ.
	if _, err := a.MarkComputeRunningWithCheckout(ctx, c.ID, running, 0); err != nil {
		t.Fatalf("MarkComputeRunningWithCheckout reading none: %v", err)
	}

	if got := wsOf(t, a, ws.ID).VolumeBytes; got != int64(48*config.GiB) {
		t.Fatalf("a start that read none changed the charge to %d", got)
	}

	// A START ASKED AGAIN THAT READ IT AT ANOTHER SIZE IS WHAT THE DEVICE SAYS.
	if _, err := a.MarkComputeRunningWithCheckout(ctx, c.ID, running, int64(64*config.GiB)); err != nil {
		t.Fatalf("MarkComputeRunningWithCheckout asked again: %v", err)
	}

	if got := wsOf(t, a, ws.ID).VolumeBytes; got != int64(64*config.GiB) {
		t.Fatalf("a later read charged %d, want %d", got, 64*config.GiB)
	}
}
