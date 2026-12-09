package app

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A START ITS HOST KEEPS NOT ATTEMPTING IS ASKED AGAIN LESS AND LESS OFTEN, never more than five
// minutes apart (#1687's follow-up): a host that cannot take it is not asked every pass for ever.
func TestAStartNotAttemptedIsAskedAgainLessOften(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	clock := newTestClock()
	ctl, a, wire := controllerOver(t, workspacectl.WithClock(clock.now))
	wire.unattempted = true

	if _, _, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 7777, Image: "img@g1", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	}); err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	pass := func() int {
		t.Helper()

		if err := ctl.Pass(ctx); err != nil {
			t.Logf("the pass reported: %v", err)
		}

		return wire.count(nodeapi.CommandGoldenBuild)
	}

	if n := pass(); n != 1 {
		t.Fatalf("the first pass asked %d starts, want 1", n)
	}

	// EVERY PASS WITHIN ITS WAIT ASKS NOTHING; the first past it asks once, and the wait doubles.
	for i, wait := range []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second} {
		clock.advance(wait - time.Second)

		if n := pass(); n != i+1 {
			t.Fatalf("a pass %s into a %s wait asked %d starts, want %d", wait-time.Second, wait, n, i+1)
		}

		clock.advance(time.Second)

		if n := pass(); n != i+2 {
			t.Fatalf("a pass at the end of a %s wait asked %d starts, want %d", wait, n, i+2)
		}
	}

	// NEVER MORE THAN FIVE MINUTES APART, however long it has waited.
	for range 12 {
		clock.advance(5 * time.Minute)
		pass()
	}

	before := wire.count(nodeapi.CommandGoldenBuild)
	clock.advance(5 * time.Minute)

	if n := pass(); n != before+1 {
		t.Errorf("a start five minutes after its last ask asked %d starts, want %d", n, before+1)
	}
}

// A RESUME ITS HOST KEEPS NOT ATTEMPTING IS SAID ONCE IT HAS WAITED TEN MINUTES (#1687's follow-up):
// once as a warning, and on its workspace, which its show reads, and cleared by the start that runs.
func TestAResumeWaitingPastItsThresholdIsSaidOnItsWorkspace(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	clock := newTestClock()

	var logs bytes.Buffer

	ctl, a, wire, _, _ := controllerLogging(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
		slog.New(slog.NewTextHandler(&logs, nil)), workspacectl.WithClock(clock.now))
	ws := runningWorkspace(t, ctl, a)

	sealable(t, a)

	if err := ctl.Suspend(ctx, ws.ID, "octocat", false); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 3)

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateSuspended {
		t.Fatalf("the workspace is %s (%v), want suspended", got.State, err)
	}

	wire.mu.Lock()
	wire.unattempted = true
	wire.mu.Unlock()

	if err := ctl.Request(ctx, ws.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("request a resume: %v", err)
	}

	// NINE MINUTES OF REFUSALS SAY NOTHING; TEN SAY IT, ONCE.
	for range 9 {
		passes(t, ctl, 1)
		clock.advance(time.Minute)
	}

	if got, _ := a.Workspace(ctx, ws.ID); got.StartWaiting != "" || strings.Contains(logs.String(), "past its threshold") {
		t.Fatalf("a resume waiting nine minutes was said: %q", got.StartWaiting)
	}

	for range 12 {
		clock.advance(time.Minute)
		passes(t, ctl, 1)
	}

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateResuming || !strings.Contains(got.StartWaiting, "no node process") ||
		got.StartWaitingSince == "" {
		t.Fatalf("a resume waiting past its threshold is %s, waiting %q since %q (%v); want said on its workspace",
			got.State, got.StartWaiting, got.StartWaitingSince, err)
	}

	if n := strings.Count(logs.String(), "past its threshold"); n != 1 {
		t.Errorf("the waiting start was warned of %d times, want once", n)
	}

	// THE START THAT RUNS CLEARS IT.
	wire.mu.Lock()
	wire.unattempted = false
	wire.mu.Unlock()

	clock.advance(5 * time.Minute)
	passes(t, ctl, 3)

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateRunning ||
		got.StartWaiting != "" || got.StartWaitingSince != "" {
		t.Errorf("the resume that ran is %s, waiting %q since %q (%v); want running, waiting on nothing", got.State,
			got.StartWaiting, got.StartWaitingSince, err)
	}
}
