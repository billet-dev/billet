package nodeplane

import (
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// A REMOVAL THAT KEEPS ITS HOME IS HANDED ONLY TO A PROCESS THAT DOES (#1182): an older one would
// drop the asking unread and stop the VMM.
func TestARemovalKeepingItsHomeIsHandedOnlyToAProcessAtItsWire(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	register := func(incarnation string, version int) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = version, nodeapi.MinVersion, incarnation
		node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Suspends: true}

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register %s: %v", incarnation, err)
		}
	}

	removal := nodeapi.WorkspaceCommand{Compute: "c1", Workspace: "w1", KeepHome: &nodeapi.KeepHome{}}

	send := func() chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceDestroySaved, removal,
				WorkspaceDispatch{Provider: config.ProviderFirecracker})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register("behind", nodeapi.VersionHomeKept-1)
	answered := send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "behind"); err != nil || took {
		t.Fatalf("a process a version behind was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "this command needs "+strconv.Itoa(nodeapi.VersionHomeKept)) {
		t.Fatalf("a removal keeping its home a process a version behind was not handed answered %+v, want its "+
			"wire named", res)
	}

	register("at", nodeapi.VersionHomeKept)
	answered = send()

	cmd, took, err := p.Poll(t.Context(), "n1", "at")
	if err != nil || !took || cmd.Workspace == nil || cmd.Workspace.KeepHome == nil {
		t.Fatalf("a process at the wire polled %+v, %t, %v, want the removal keeping its home", cmd, took, err)
	}

	if err := p.Result("n1", "at", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the removal answered %+v", res)
	}
}

// ONLY A REMOVAL WITHOUT DISCARD KEEPS A HOME (#1182): asked of anything else it is refused before
// anything is queued.
func TestOnlyARemovalWithoutDiscardKeepsAHome(t *testing.T) {
	t.Parallel()

	for kind, refused := range map[nodeapi.CommandKind]bool{
		nodeapi.CommandWorkspaceDestroySaved: false, nodeapi.CommandWorkspaceDestroy: true,
		nodeapi.CommandWorkspaceSuspend: true, nodeapi.CommandWorkspaceLaunch: true,
	} {
		if why := refusedHomeFields(kind, nodeapi.WorkspaceCommand{KeepHome: &nodeapi.KeepHome{}}); (why != "") != refused {
			t.Errorf("a %s keeping its home is refused for %q, want refused %t", kind, why, refused)
		}
	}
}
