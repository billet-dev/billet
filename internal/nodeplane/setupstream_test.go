package nodeplane

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// A WORKSPACE'S SETUP IS ASKED ONLY OF A PROCESS THAT ASKS IT (#1588): its stream's floor is
// VersionWorkspaceSetup, on the interactive channel, and it reaches a restored fork's guest,
// which only a process proving its forks unique may be asked.
func TestASetupsStreamIsOpenedOnlyAtItsWire(t *testing.T) {
	t.Parallel()

	if got := minStreamWire(nodeapi.StreamWorkspaceSetup); got != nodeapi.VersionWorkspaceSetup {
		t.Errorf("a setup's stream needs wire %d, want %d", got, nodeapi.VersionWorkspaceSetup)
	}

	if !workspaceStream(nodeapi.StreamWorkspaceSetup) {
		t.Error("a setup's stream is not held to a workspace's guest's rules")
	}

	if got := nodeapi.StreamClass(nodeapi.StreamWorkspaceSetup); got != nodeapi.ChannelInteractive {
		t.Errorf("a setup's stream is carried on the %s channel, want interactive", got)
	}
}

// A LAUNCH ASKING ITS REPOSITORY'S SETUP IS HANDED ONLY TO A PROCESS THAT ASKS IT (#1588),
// whatever floor its caller named: the plane reads the ask from the body, so a process at
// the clone's wire and below the setup's is handed nothing, and one at it the launch whole.
func TestALaunchAskingItsSetupGoesOnlyToAProcessThatAsksIt(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	register := func(version int, incarnation string) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = version, nodeapi.MinVersion, incarnation

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register at %d: %v", version, err)
		}
	}

	launch := nodeapi.WorkspaceCommand{Compute: "c1", Repository: "acme/web", Snapshot: "gold-1",
		Network: &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{}},
		Clone:   &nodeapi.WorkspaceClone{Ref: "main", Setup: true}, Deliveries: nodeapi.WorkspaceDeliveries{aToken()}}

	send := func() chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceLaunch, launch,
				WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register(nodeapi.VersionWorkspaceSetup-1, "older")

	answered := send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
		t.Fatalf("a process below the setup's wire was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") {
		t.Fatalf("the launch an older process was not handed answered %+v, want not delivered", res)
	}

	register(nodeapi.VersionWorkspaceSetup, "current")

	answered = send()

	cmd, took, err := p.Poll(t.Context(), "n1", "current")
	if err != nil || !took || cmd.Workspace == nil || cmd.Workspace.Clone == nil || !cmd.Workspace.Clone.Setup {
		t.Fatalf("a process at the setup's wire polled %+v, %t, %v, want the launch asking its setup", cmd, took, err)
	}

	if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the launch answered %+v", res)
	}
}
