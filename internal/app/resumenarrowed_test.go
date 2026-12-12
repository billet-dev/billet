package app

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// A CLAIMED RESUME THE CONFIGURATION NARROWED BEFORE ITS DISPATCH WAITS, ITS GENERATION KEPT (#1447): no
// host is handed it while the configuration refuses its start, its workspace is never sent to recovery,
// it says why, and once the configuration covers it again the same generation resumes.
func TestAResumeNarrowedAfterItsClaimWaitsAndKeepsItsGeneration(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"example.com"}}}}
	clock := newTestClock()
	ctl, a, wire, _, _ := controllerLogging(t, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)),
		workspacectl.WithGenerationKeys(&countingGenerationKeys{}), workspacectl.WithClock(clock.now))
	ws := runningWorkspace(t, ctl, a)

	sealable(t, a)

	if err := ctl.Suspend(ctx, ws.ID, "octocat", false); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 3)

	if err := ctl.Request(ctx, ws.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("request a resume: %v", err)
	}

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateSuspended {
		t.Fatalf("the workspace is %s (%v), want suspended with its resume asked", got.State, err)
	}

	// THE CLAIM, then the configuration narrowed before any pass dispatches it.
	cmp, generation, err := a.BeginResume(ctx, ws.ID, got.Epoch)
	if err != nil {
		t.Fatalf("BeginResume: %v", err)
	}

	cfg.Network.Egress.Allow = []string{}

	passes(t, ctl, 3)

	if n := wire.count(nodeapi.CommandWorkspaceResume); n != 0 {
		t.Fatalf("a resume the configuration refuses was handed to its host %d times", n)
	}

	got, err = a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateResuming {
		t.Fatalf("the narrowed resume's workspace is %s (%v), want resuming, never sent to recovery", got.State, err)
	}

	if c, err := a.WorkspaceCompute(ctx, cmp.ID); err != nil || c.Phase != workspace.PhasePlaced {
		t.Fatalf("the narrowed resume's compute is %s (%v), want still placed", c.Phase, err)
	}

	if waiting, _ := got.WaitingStart(); !strings.Contains(waiting, "would be refused by server.workspaces now") {
		t.Errorf("the narrowed resume says it waits %q, want the configuration named", waiting)
	}

	// WIDENED AGAIN, ITS HOST NOT TAKING IT YET: the configuration's reason is said no more.
	wire.mu.Lock()
	wire.unattempted = true
	wire.mu.Unlock()

	cfg.Network.Egress.Allow = []string{"example.com"}

	passes(t, ctl, 1)

	got, err = a.Workspace(ctx, ws.ID)
	if waiting, _ := got.WaitingStart(); err != nil || strings.Contains(waiting, "server.workspaces") {
		t.Fatalf("once the configuration covers it again the resume says it waits %q (%v), want the configuration "+
			"named no more", waiting, err)
	}

	// TAKEN: the same compute, and with it the same generation, resumes.
	wire.mu.Lock()
	wire.unattempted = false
	wire.mu.Unlock()

	// ITS NEXT ASK BACKED OFF by the not-attempted answer, so the clock moves on to it.
	for range 10 {
		clock.advance(time.Minute)
		passes(t, ctl, 1)
	}

	if n := wire.count(nodeapi.CommandWorkspaceResume); n == 0 {
		t.Fatal("the resume was never sent once the configuration covered it again")
	}

	wire.mu.Lock()
	var sentCompute string
	for _, c := range wire.asked {
		if c.Kind == nodeapi.CommandWorkspaceResume {
			sentCompute = c.Workspace.Compute
		}
	}
	wire.mu.Unlock()

	if sentCompute != cmp.ID {
		t.Errorf("the resume went to compute %s, want the claimed %s, which carries generation %s", sentCompute,
			cmp.ID, generation.ID)
	}

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateRunning {
		t.Errorf("the widened resume's workspace is %s (%v), want running", got.State, err)
	}
}
