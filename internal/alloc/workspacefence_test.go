package alloc

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/workspace"
)

// A REQUEST FENCED ON A COMPUTE IS TAKEN ONLY WHILE THE WORKSPACE RUNS ON IT (#1426), decided in the
// transaction that records it: a scheduled run's removal or suspend, decided on the compute its run
// was created on, is never applied to a session its owner suspended and resumed since. An empty
// compute fences nothing.
func TestARequestFencedOnAComputeIsTakenOnlyOnIt(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a) // a deployment that suspends has a sealing key (#514)
	g := publishedGolden(t, a, epoch)

	// ON ITS COMPUTE: taken.
	ws, c := runningWorkspace(t, a, g, "on-its-compute")
	if err := a.RequestSuspendOn(ctx, ws.ID, c.ID, "schedule:nightly", false); err != nil {
		t.Fatalf("a suspend fenced on the workspace's compute answered %v, want it taken", err)
	}

	if got := wsOf(t, a, ws.ID); got.Request != workspace.RequestSuspend {
		t.Fatalf("a suspend fenced on its compute left the request %q", got.Request)
	}

	removed, rc := runningWorkspace(t, a, g, "removed-on-its-compute")
	if err := a.RequestRemovalOn(ctx, removed.ID, rc.ID, "schedule:nightly", true); err != nil {
		t.Fatalf("a removal fenced on the workspace's compute answered %v, want it taken", err)
	}

	if got := wsOf(t, a, removed.ID); !got.GuardedRemoval() {
		t.Fatalf("a removal fenced on its compute recorded %+v", got)
	}

	// SUSPENDED, holding no compute: no longer on the one a request names.
	suspended, sc := runningWorkspace(t, a, g, "suspended")
	suspendFor(t, a, suspended.ID, sc)

	if err := a.RequestRemovalOn(ctx, suspended.ID, sc.ID, "schedule:nightly", false); !errors.Is(err,
		ErrWorkspaceMoved) {
		t.Errorf("a removal fenced on the compute a suspended workspace left answered %v, want ErrWorkspaceMoved", err)
	}

	// FAILED FOR GOOD: refused as a workspace that takes no request, as it always was, never as one
	// that moved, so its asker reads it as it is.
	failed, fc := runningWorkspace(t, a, g, "failed")
	if err := a.MarkComputeGone(ctx, fc.ID, fc.Epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspaces SET state = 'failed', current_compute = '' WHERE id = $1`,
			failed.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := a.RequestRemovalOn(ctx, failed.ID, fc.ID, "schedule:nightly", true); !errors.Is(err,
		ErrWorkspaceRefused) || errors.Is(err, ErrWorkspaceMoved) {
		t.Errorf("a removal fenced on the compute of a failed workspace answered %v, want its refusal as one that "+
			"takes none", err)
	}

	// NO COMPUTE NAMED fences nothing.
	unfenced, _ := runningWorkspace(t, a, g, "unfenced")
	if err := a.RequestRemovalOn(ctx, unfenced.ID, "", "schedule:nightly", true); err != nil {
		t.Fatalf("a removal fenced on no compute answered %v, want it taken", err)
	}

	// SUSPENDED AND RESUMED BY ITS OWNER since its asker read it: its current compute is another, and
	// neither request is taken, nor anything recorded.
	moved, old := runningWorkspace(t, a, g, "moved")
	suspendFor(t, a, moved.ID, old)

	if err := a.RequestWorkspace(ctx, moved.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	resumed, _, err := a.BeginResume(ctx, moved.ID, wsOf(t, a, moved.ID).Epoch)
	if err != nil {
		t.Fatalf("BeginResume: %v", err)
	}

	launchedAndRunning(t, a, resumed.ID, resumed.Epoch)

	if err := a.FinishStart(ctx, moved.ID, wsOf(t, a, moved.ID).Epoch, resumed.ID); err != nil {
		t.Fatalf("FinishStart: %v", err)
	}

	// RUNNING AGAIN, ON ANOTHER COMPUTE, as its owner's resumed session: what an unfenced request
	// would be applied to.
	before := wsOf(t, a, moved.ID)
	if before.State != workspace.StateRunning || before.CurrentCompute != resumed.ID || resumed.ID == old.ID {
		t.Fatalf("the resumed workspace is %s on %q, want running on %s, not %s", before.State, before.CurrentCompute,
			resumed.ID, old.ID)
	}

	for name, ask := range map[string]func() error{
		"removal": func() error { return a.RequestRemovalOn(ctx, moved.ID, old.ID, "schedule:nightly", false) },
		"guarded removal": func() error {
			return a.RequestRemovalOn(ctx, moved.ID, old.ID, "schedule:nightly", true)
		},
		"suspend": func() error { return a.RequestSuspendOn(ctx, moved.ID, old.ID, "schedule:nightly", false) },
	} {
		if err := ask(); !errors.Is(err, ErrWorkspaceMoved) || !errors.Is(err, ErrWorkspaceRefused) {
			t.Errorf("a %s fenced on the compute its owner resumed away from answered %v, want ErrWorkspaceMoved",
				name, err)
		}

		if after := wsOf(t, a, moved.ID); after.Request != before.Request || after.RequestedBy != before.RequestedBy ||
			after.Epoch != before.Epoch {
			t.Errorf("a refused %s moved the workspace: %+v, was %+v", name, after, before)
		}
	}
}

// suspendFor suspends the running workspace id off its compute c, as its owner's suspend does.
func suspendFor(t *testing.T, a *Allocator, id string, c workspace.Compute) {
	t.Helper()

	ctx := t.Context()

	if err := a.RequestWorkspace(ctx, id, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	gen, err := a.BeginSuspend(ctx, id, wsOf(t, a, id).Epoch)
	if err != nil {
		t.Fatalf("BeginSuspend: %v", err)
	}

	if err := a.CompleteGeneration(ctx, gen.ID, workspace.GenerationEvidence{
		Workspace: id, Generation: gen.ID, Source: c.ID, Fingerprint: wsFingerprint, Record: "r",
		State: "s", Memory: "m", SystemSnap: "sys@g", VolumeSnap: "vol@g",
	}); err != nil {
		t.Fatalf("CompleteGeneration: %v", err)
	}

	if err := a.MarkComputeGone(ctx, c.ID, c.Epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}
}
