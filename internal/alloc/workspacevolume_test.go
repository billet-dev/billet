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
		{"below a checkout's bound", NodeRegistration{RunsWorkspaces: true, WorkspaceVolumeBytes: 1 << 29}, 0},
		{"past a checkout's bound", NodeRegistration{RunsWorkspaces: true, WorkspaceVolumeBytes: 1<<44 + 1<<20}, 0},
		{"no whole MiB", NodeRegistration{RunsWorkspaces: true, WorkspaceVolumeBytes: 1<<35 + 1}, 0},
		{"not said", NodeRegistration{RunsWorkspaces: true}, 0},
	} {
		if got := recordedVolumeBytes(tc.reg); got != tc.wanted {
			t.Errorf("%s: recorded %d, want %d", tc.name, got, tc.wanted)
		}
	}
}

// sizedWorkspaceHost registers wsHost again saying it creates checkouts at bytes, its fingerprint
// recorded under the new registration.
func sizedWorkspaceHost(t *testing.T, a *Allocator, bytes int64) {
	t.Helper()

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces, reg.WorkspaceVolumeBytes = true, bytes

	e, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode saying %d: %v", bytes, err)
	}

	if err := a.RecordNodeFingerprint(t.Context(), wsHost, e, wsImage, wsFingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}
}

// A WORKSPACE'S CHECKOUT IS CHARGED ONLY THE SIZE ITS START READ IT AT, IN THE TRANSACTION THAT
// MARKS THAT START'S COMPUTE RUNNING (#516): nothing is charged before, not even what its node says
// it creates a checkout at, a start that read none leaves what was recorded, a start fenced off
// records nothing, and a later read is what the checkout is.
func TestAWorkspaceIsChargedTheSizeItsStartReadItsCheckoutAt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	sizedWorkspaceHost(t, a, int64(32*config.GiB))

	ws, c := createWorkspace(t, a, g, "read")

	if got := wsOf(t, a, ws.ID); got.VolumeBytes != 0 || got.ReservedVolumeBytes != int64(32*config.GiB) {
		t.Fatalf("a workspace not yet started is charged %d and reserved %d for its checkout; want nothing "+
			"charged, its node's word taken only as a reservation of %d", got.VolumeBytes, got.ReservedVolumeBytes,
			32*config.GiB)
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

// A FIND'S READ OF A RUNNING VMM'S CHECKOUT IS RECORDED AS THE WORKSPACE'S CHARGE (#516), without
// moving its epoch, and its reservation is left as it was; a size that is no size is refused.
func TestAFindsReadOfACheckoutIsItsCharge(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	sizedWorkspaceHost(t, a, int64(32*config.GiB))

	ws, _ := runningWorkspace(t, a, g, "found")
	before := wsOf(t, a, ws.ID)

	for _, size := range []int64{0, -1} {
		if err := a.RecordCheckoutBytes(ctx, ws.ID, size); err == nil {
			t.Errorf("a checkout read at %d bytes was recorded", size)
		}
	}

	if err := a.RecordCheckoutBytes(ctx, ws.ID, int64(40*config.GiB)); err != nil {
		t.Fatalf("RecordCheckoutBytes: %v", err)
	}

	got := wsOf(t, a, ws.ID)
	if got.VolumeBytes != int64(40*config.GiB) || got.ReservedVolumeBytes != before.ReservedVolumeBytes ||
		got.Epoch != before.Epoch || got.UpdatedAt != before.UpdatedAt {
		t.Errorf("after the find the workspace is charged %d, reserved %d, at epoch %d (updated %s); want %d, %d, "+
			"%d (%s)", got.VolumeBytes, got.ReservedVolumeBytes, got.Epoch, got.UpdatedAt, 40*config.GiB,
			before.ReservedVolumeBytes, before.Epoch, before.UpdatedAt)
	}
}

// A RECOVERY FORGETS ITS CHECKOUT'S SIZE (#516): its launch claims the checkout again and reads it
// again, and one a restored ledger still names may have been deleted and is created again at
// whatever size its node creates, so what was read before is never carried across as read; until
// then it reserves the most of what was read and reserved and what its new node says.
func TestARecoveryForgetsItsCheckoutsSize(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	ws, c := createWorkspace(t, a, g, "recovered")

	launching, err := a.MarkComputeLaunching(ctx, c.ID, c.Epoch, wsHolder)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	running, err := a.MarkComputeRunningWithCheckout(ctx, c.ID, launching, int64(48*config.GiB))
	if err != nil {
		t.Fatalf("MarkComputeRunningWithCheckout: %v", err)
	}

	if err := a.MarkComputeGone(ctx, c.ID, running, workspace.ProofInventoryAbsent, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if err := a.RequestRecover(ctx, ws.ID, "octocat"); err != nil {
		t.Fatalf("RequestRecover: %v", err)
	}

	asked := wsOf(t, a, ws.ID)
	if asked.VolumeBytes != int64(48*config.GiB) {
		t.Fatalf("before its recovery began the workspace is charged %d, want what its start read", asked.VolumeBytes)
	}

	// ITS NEW NODE SAYS LESS THAN WAS READ: the checkout that exists is reserved at what it was read at.
	sizedWorkspaceHost(t, a, int64(16*config.GiB))

	if _, err := a.BeginRecover(ctx, ws.ID, asked.Epoch, g.ID, "", false); err != nil {
		t.Fatalf("BeginRecover: %v", err)
	}

	if got := wsOf(t, a, ws.ID); got.VolumeBytes != 0 || got.ReservedVolumeBytes != int64(48*config.GiB) {
		t.Errorf("a recovery begun is charged %d and reserved %d; want its read forgotten and %d reserved, the "+
			"most of what was read and what its node says", got.VolumeBytes, got.ReservedVolumeBytes, 48*config.GiB)
	}
}
