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

// A SUSPEND ENDING THE HOLDERS OF ITS HOME IS HANDED ONLY TO A PROCESS AT ITS WIRE (#514 (d)): one a version
// behind would drop the asking unread and be refused for them, so it is never handed the suspend, and
// its caller is told which wire it needs; one at it is handed the suspend with its asking.
func TestASuspendEndingItsHoldersIsHandedOnlyToAProcessAtItsWire(t *testing.T) {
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

	suspend := nodeapi.WorkspaceCommand{Compute: "c1", Workspace: "w1", Generation: strings.Repeat("d", 32),
		GenerationKeyID: "k1", GenerationKey: nodeapi.NewCredential("a-key"), EndHolders: true}

	send := func() chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceSuspend, suspend,
				WorkspaceDispatch{Provider: config.ProviderFirecracker})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register("behind", nodeapi.VersionSuspendHolders-1)
	answered := send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "behind"); err != nil || took {
		t.Fatalf("a process a version behind was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "this command needs "+strconv.Itoa(nodeapi.VersionSuspendHolders)) {
		t.Fatalf("a suspend ending its holders a process a version behind was not handed answered %+v, want its "+
			"wire named", res)
	}

	register("at", nodeapi.VersionSuspendHolders)
	answered = send()

	cmd, took, err := p.Poll(t.Context(), "n1", "at")
	if err != nil || !took || cmd.Workspace == nil || !cmd.Workspace.EndHolders {
		t.Fatalf("a process at the wire polled %+v, %t, %v, want the suspend ending its holders", cmd, took, err)
	}

	if err := p.Result("n1", "at", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the suspend answered %+v", res)
	}
}
