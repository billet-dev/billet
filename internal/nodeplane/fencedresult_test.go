package nodeplane

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// A COMMAND FENCED TO ONE PROCESS IS ANSWERED ONLY BY THE PROCESS THAT TOOK IT (#2362). Its caller
// acts on who answered (a golden's listing recorded as the fenced registration's word, a golden's
// removal ending its charge), so an answer carrying its id from another process of the node, or
// from one that names none, is refused and consumes nothing: the command still waits, and its
// taker's own answer decides it.
func TestAFencedCommandIsAnsweredOnlyByTheProcessThatTookIt(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(30*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	node := releasedNode()
	node.Provider, node.Incarnation = config.ProviderFirecracker, "taker"
	node.Version, node.MinVersion = nodeapi.Version, nodeapi.MinVersion

	if _, err := p.Register(t.Context(), node); err != nil {
		t.Fatalf("register: %v", err)
	}

	answered := make(chan nodeapi.CommandResult, 1)

	go func() {
		res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceDestroy,
			nodeapi.WorkspaceCommand{Compute: "c1"}, WorkspaceDispatch{Incarnation: "taker"})
		if err != nil {
			res.Error = err.Error()
		}

		answered <- res
	}()

	waitForQueued(t, p, "n1")

	cmd, took, err := p.Poll(t.Context(), "n1", "taker")
	if err != nil || !took || cmd.Kind != nodeapi.CommandWorkspaceDestroy {
		t.Fatalf("the fenced process polled %+v, %t, %v; want the destroy", cmd, took, err)
	}

	// EACH ANSWER SAYS WHOSE IT IS, so the one the caller is given names its process.
	for _, other := range []string{"another", ""} {
		if err := p.Result("n1", other, nodeapi.CommandResult{ID: cmd.ID, Error: "from " + other}); !errors.Is(err, ErrSuperseded) {
			t.Fatalf("an answer from process %q: %v, want ErrSuperseded", other, err)
		}

		if inflight := p.InflightForTest("n1"); inflight != 1 {
			t.Fatalf("process %q's refused answer left %d commands in flight; want the destroy still waiting",
				other, inflight)
		}
	}

	if err := p.Result("n1", "taker", nodeapi.CommandResult{ID: cmd.ID, OK: true, Error: ""}); err != nil {
		t.Fatalf("the taker's answer: %v", err)
	}

	if res := <-answered; !res.OK || res.Error != "" || res.ID != cmd.ID {
		t.Fatalf("the destroy answered %+v; want the taker's success", res)
	}
}

// AN UNFENCED COMMAND KEEPS THE HANDOVER'S RULE: any process of its node may answer it, since a
// superseded process draining its custody reports what it took (#2362 changes only fenced ones).
func TestAnUnfencedCommandIsAnsweredByAnyProcessOfItsNode(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(30*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	node := releasedNode()
	node.Provider, node.Incarnation = config.ProviderFirecracker, "taker"
	node.Version, node.MinVersion = nodeapi.Version, nodeapi.MinVersion

	if _, err := p.Register(t.Context(), node); err != nil {
		t.Fatalf("register: %v", err)
	}

	answered := make(chan nodeapi.CommandResult, 1)

	go func() {
		res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceDestroy,
			nodeapi.WorkspaceCommand{Compute: "c1"}, WorkspaceDispatch{})
		if err != nil {
			res.Error = err.Error()
		}

		answered <- res
	}()

	waitForQueued(t, p, "n1")

	cmd, took, err := p.Poll(t.Context(), "n1", "taker")
	if err != nil || !took {
		t.Fatalf("poll: %+v, %t, %v", cmd, took, err)
	}

	if err := p.Result("n1", "another", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("another process's answer to an unfenced command: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the destroy answered %+v; want the success another process reported", res)
	}
}

// A FENCED DESTROY'S LATE ANSWER IS ITS TAKER'S TOO (#2362). A completion's destroy is fenced to the
// process holding its lease; a replacement's registration abandons it in flight, and only the
// holder's late success proves its compute gone and ends its ownership. Another process answering
// its id ends nothing, and the holder's own answer still does.
func TestAFencedDestroysLateAnswerIsTakenOnlyFromItsTaker(t *testing.T) {
	t.Parallel()

	p, _ := deliverLaunch(t)

	done := make(chan error, 1)

	go func() {
		done <- p.NewRunner().DestroyCompletedBound(
			t.Context(), 7, "Succeeded", "l1", "n1", 1, alloc.PhaseDone, dispatch.CacheAuthority{})
	}()

	var cmd nodeapi.Command

	for deadline := time.Now().Add(60 * time.Second); ; {
		got, took, err := p.Poll(t.Context(), "n1", "first")
		if err != nil {
			t.Fatalf("poll: %v", err)
		}

		if took {
			cmd = got

			break
		}

		if time.Now().After(deadline) {
			t.Fatal("the holder's fenced destroy was never delivered")
		}
	}

	if cmd.Kind != nodeapi.CommandDestroy {
		t.Fatalf("the holder polled a %s; want its fenced destroy", cmd.Kind)
	}

	if _, err := p.Register(t.Context(), nodeapi.RegisterRequest{
		Version: nodeapi.Version, Node: "n1", Provider: config.ProviderDocker,
		Deployment: deployment, Incarnation: "second", VCPU: 8, Memory: 32 * config.GiB,
	}); err != nil {
		t.Fatalf("register the replacement: %v", err)
	}

	if err := <-done; err == nil || !strings.Contains(err.Error(), "re-registered while this command was in flight") {
		t.Fatalf("a destroy abandoned in flight by a re-registration: %v, want it said so", err)
	}

	for _, other := range []string{"second", ""} {
		if err := p.Result("n1", other, nodeapi.CommandResult{ID: cmd.ID, OK: true}); !errors.Is(err, ErrSuperseded) {
			t.Fatalf("process %q's answer to the holder's destroy: %v, want ErrSuperseded", other, err)
		}

		if !p.OwnsForTest("l1", "n1", "first") {
			t.Fatalf("process %q's answer to the holder's destroy ended the holder's ownership", other)
		}
	}

	if err := p.Result("n1", "first", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("the holder's late answer: %v", err)
	}

	if p.OwnsForTest("l1", "n1", "first") {
		t.Error("the holder's own late success left its ownership behind")
	}
}

// AND AFTER ITS NODE HAS WITHDRAWN (#2362): a fenced destroy's tombstone outlives its node's
// record, and only its taker's late answer is settled through it.
func TestAFencedDestroysLateAnswerAfterAWithdrawalIsTakenOnlyFromItsTaker(t *testing.T) {
	t.Parallel()

	p := testPlane(t, WithCommandTimeout(time.Hour), WithRegistrar(newLedger()))
	registerAs(t, p, "p1")

	launched := make(chan error, 1)

	go func() {
		launched <- p.NewRunner().Launch(t.Context(), testLease(), dispatch.Job{RequestID: 7})
	}()

	waitFor(t, "the launch to be queued", func() bool { return p.QueuedForTest("n1") == 1 })

	launch, took, err := p.Poll(t.Context(), "n1", "p1")
	if err != nil || !took {
		t.Fatalf("the node did not take the launch: took=%v err=%v", took, err)
	}

	if err := p.Result("n1", "p1", nodeapi.CommandResult{ID: launch.ID, OK: true}); err != nil {
		t.Fatalf("report the launch: %v", err)
	}

	if err := <-launched; err != nil {
		t.Fatalf("Launch: %v", err)
	}

	destroyed := make(chan error, 1)

	go func() {
		destroyed <- p.NewRunner().DestroyCompletedBound(
			t.Context(), 7, "Succeeded", "l1", "n1", 1, alloc.PhaseDone, dispatch.CacheAuthority{})
	}()

	waitFor(t, "the destroy to be queued", func() bool { return p.QueuedForTest("n1") == 1 })

	destroy, took, err := p.Poll(t.Context(), "n1", "p1")
	if err != nil || !took || destroy.Kind != nodeapi.CommandDestroy {
		t.Fatalf("the node did not take its fenced destroy: kind=%s took=%v err=%v", destroy.Kind, took, err)
	}

	if err := p.Withdraw(t.Context(), "n1", "p1"); err != nil {
		t.Fatalf("Withdraw: %v", err)
	}

	if err := <-destroyed; err == nil || !strings.Contains(err.Error(), "withdrew") {
		t.Fatalf("a destroy in flight when its node withdrew: %v, want it said so", err)
	}

	for _, other := range []string{"p2", ""} {
		if err := p.Result("n1", other, nodeapi.CommandResult{ID: destroy.ID, OK: true}); !errors.Is(err, ErrSuperseded) {
			t.Fatalf("process %q's late answer to the withdrawn node's destroy: %v, want ErrSuperseded", other, err)
		}

		if !p.OwnsForTest("l1", "n1", "p1") {
			t.Fatalf("process %q's late answer ended the taker's ownership", other)
		}
	}

	if err := p.Result("n1", "p1", nodeapi.CommandResult{ID: destroy.ID, OK: true}); err != nil {
		t.Fatalf("the taker's late answer: %v", err)
	}

	if p.OwnsForTest("l1", "n1", "p1") {
		t.Error("the taker's own late success left its ownership behind")
	}
}

// AND ONE ITS CALLER STOPPED WAITING FOR (#2362): a fenced destroy whose caller gave up is
// tombstoned as fenced, so only its taker's late success ends the ownership it proves gone.
func TestAFencedDestroyItsCallerGaveUpOnIsAnsweredOnlyByItsTaker(t *testing.T) {
	t.Parallel()

	p, _ := deliverLaunch(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)

	go func() {
		done <- p.NewRunner().DestroyCompletedBound(
			ctx, 7, "Succeeded", "l1", "n1", 1, alloc.PhaseDone, dispatch.CacheAuthority{})
	}()

	var cmd nodeapi.Command

	for deadline := time.Now().Add(60 * time.Second); ; {
		got, took, err := p.Poll(t.Context(), "n1", "first")
		if err != nil {
			t.Fatalf("poll: %v", err)
		}

		if took {
			cmd = got

			break
		}

		if time.Now().After(deadline) {
			t.Fatal("the holder's fenced destroy was never delivered")
		}
	}

	if cmd.Kind != nodeapi.CommandDestroy {
		t.Fatalf("the holder polled a %s; want its fenced destroy", cmd.Kind)
	}

	// THE LAUNCH deliverLaunch delivered stays in flight beside it, unanswered.
	before := p.InflightForTest("n1")

	cancel()

	if err := <-done; err == nil {
		t.Fatal("a destroy its caller gave up on reported success")
	}

	if inflight := p.InflightForTest("n1"); inflight != before-1 {
		t.Fatalf("%d commands in flight after the destroy was given up on, %d before; want it no longer in "+
			"flight", inflight, before)
	}

	for _, other := range []string{"second", ""} {
		if err := p.Result("n1", other, nodeapi.CommandResult{ID: cmd.ID, OK: true}); !errors.Is(err, ErrSuperseded) {
			t.Fatalf("process %q's late answer to the holder's destroy: %v, want ErrSuperseded", other, err)
		}

		if !p.OwnsForTest("l1", "n1", "first") {
			t.Fatalf("process %q's late answer ended the holder's ownership", other)
		}
	}

	if err := p.Result("n1", "first", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("the holder's late answer: %v", err)
	}

	if p.OwnsForTest("l1", "n1", "first") {
		t.Error("the holder's own late success left its ownership behind")
	}
}
