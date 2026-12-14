package app

import (
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// A SUSPEND ITS NODE DOES NOT ANSWER IS ASKED AGAIN AT A PACE THAT GROWS (#2071), never every pass: a
// suspension whose undo could not be proved answered the same every 5 s for 2.5 hours on the reference
// deployment. Asked again at 5 s, then 10 s; once its node answers, it is carried out.
func TestASuspendItsNodeDoesNotAnswerIsAskedAtAPace(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"answered not done", "its answer lost", "captured, its stop not proved"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			suspendPaced(t, mode)
		})
	}
}

// suspendPaced is TestASuspendItsNodeDoesNotAnswerIsAskedAtAPace with its node answering a suspend as
// mode says.
func suspendPaced(t *testing.T, mode string) {
	t.Helper()

	clock := &tokenClock{t: time.Date(2026, 12, 13, 20, 30, 0, 0, time.UTC)}

	ctl, a, wire, _, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
		workspacectl.WithClock(clock.now))

	ws := runningWorkspace(t, ctl, a)
	sealable(t, a)

	wire.mu.Lock()
	wire.suspendSilent = mode == "answered not done"
	wire.suspendLost = mode == "its answer lost"
	wire.suspendNotStopped = mode == "captured, its stop not proved"
	wire.mu.Unlock()

	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestSuspend, "test"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	asked := func() int { return wire.count(nodeapi.CommandWorkspaceSuspend) }

	passes(t, ctl, 1)

	if n := asked(); n != 1 {
		t.Fatalf("the suspend was asked %d times in its first pass, want once", n)
	}

	// A CAPTURE NOT STOPPED IS STILL RECORDED, its evidence kept: only its stop is asked again.
	if mode == "captured, its stop not proved" {
		gens, err := a.Generations(t.Context(), ws.ID)
		if err != nil || len(gens) != 1 || gens[0].State != workspace.GenerationComplete {
			t.Fatalf("the capture's generation is %+v (%v), want it complete", gens, err)
		}
	}

	for _, step := range []struct {
		advance time.Duration
		passes  int
		want    int
	}{
		{0, 3, 1},                           // within its first 5 s: not asked again.
		{5 * time.Second, 1, 2},             // at 5 s: asked again, and its wait doubles.
		{5 * time.Second, 2, 2},             // 5 s later, inside the 10 s: not asked.
		{5*time.Second + time.Second, 1, 3}, // past the 10 s: asked again.
	} {
		clock.advance(step.advance)
		passes(t, ctl, step.passes)

		if n := asked(); n != step.want {
			t.Fatalf("after %s more, the suspend was asked %d times, want %d", step.advance, n, step.want)
		}
	}

	// ITS NODE ANSWERS: the next ask at its pace carries it out.
	wire.mu.Lock()
	wire.suspendSilent, wire.suspendLost, wire.suspendNotStopped = false, false, false
	wire.mu.Unlock()

	clock.advance(25 * time.Second)

	if got := settleTo(t, ctl, ws.ID, a, workspace.StateSuspended); got.State != workspace.StateSuspended {
		t.Fatalf("the workspace is %s once its node answered, want suspended", got.State)
	}
}

// A CAPTURE WHOSE EVIDENCE THE LEDGER REFUSES AND WHOSE STOP IS NOT PROVED IS PACED TOO (#2071): the
// pace is set before the evidence is recorded, so its refusal does not send the suspend every pass.
func TestARefusedCaptureNotStoppedIsPaced(t *testing.T) {
	t.Parallel()

	clock := &tokenClock{t: time.Date(2026, 12, 13, 20, 30, 0, 0, time.UTC)}

	ctl, a, wire, _, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
		workspacectl.WithClock(clock.now))

	ws := runningWorkspace(t, ctl, a)
	sealable(t, a)

	wire.mu.Lock()
	wire.badSuspend, wire.suspendNotStopped = true, true
	wire.mu.Unlock()

	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestSuspend, "test"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	if err := ctl.Pass(t.Context()); !errors.Is(err, alloc.ErrEvidenceRefused) {
		t.Fatalf("the pass answered %v, want the evidence refused", err)
	}

	// REFUSED, ITS GENERATION IS STILL BEING WRITTEN, never complete on evidence of another.
	if gens, err := a.Generations(t.Context(), ws.ID); err != nil || len(gens) != 1 ||
		gens[0].State != workspace.GenerationWriting {
		t.Fatalf("the capture's generation is %+v (%v), want it still writing", gens, err)
	}

	asked := wire.count(nodeapi.CommandWorkspaceSuspend)

	passes(t, ctl, 3)

	if n := wire.count(nodeapi.CommandWorkspaceSuspend) - asked; n != 0 {
		t.Fatalf("a refused capture not stopped was asked %d more times within its pace", n)
	}

	clock.advance(5 * time.Second)
	passes(t, ctl, 1)

	if n := wire.count(nodeapi.CommandWorkspaceSuspend) - asked; n != 1 {
		t.Fatalf("a refused capture not stopped was asked %d more times at its pace, want once", n)
	}
}
