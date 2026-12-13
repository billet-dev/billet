package alloc

import (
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

	// NO COMPUTE NAMED fences nothing.
	unfenced, _ := runningWorkspace(t, a, g, "unfenced")
	if err := a.RequestRemovalOn(ctx, unfenced.ID, "", "schedule:nightly", true); err != nil {
		t.Fatalf("a removal fenced on no compute answered %v, want it taken", err)
	}

	// SUSPENDED AND RESUMED BY ITS OWNER since its asker read it: its current compute is another, and
	// neither request is taken, nor anything recorded.
	moved, old := runningWorkspace(t, a, g, "moved")
	if err := a.RequestWorkspace(ctx, moved.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	gen, err := a.BeginSuspend(ctx, moved.ID, wsOf(t, a, moved.ID).Epoch)
	if err != nil {
		t.Fatalf("BeginSuspend: %v", err)
	}

	if err := a.CompleteGeneration(ctx, gen.ID, workspace.GenerationEvidence{
		Workspace: moved.ID, Generation: gen.ID, Source: old.ID, Fingerprint: wsFingerprint, Record: "r",
		State: "s", Memory: "m", SystemSnap: "sys@g", VolumeSnap: "vol@g",
	}); err != nil {
		t.Fatalf("CompleteGeneration: %v", err)
	}

	if err := a.MarkComputeGone(ctx, old.ID, old.Epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if err := a.RequestWorkspace(ctx, moved.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	if _, _, err := a.BeginResume(ctx, moved.ID, wsOf(t, a, moved.ID).Epoch); err != nil {
		t.Fatalf("BeginResume: %v", err)
	}

	before := wsOf(t, a, moved.ID)
	if before.CurrentCompute == "" || before.CurrentCompute == old.ID {
		t.Fatalf("the resumed workspace runs on %q, want a compute other than %s", before.CurrentCompute, old.ID)
	}

	for name, ask := range map[string]func() error{
		"removal": func() error { return a.RequestRemovalOn(ctx, moved.ID, old.ID, "schedule:nightly", false) },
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
