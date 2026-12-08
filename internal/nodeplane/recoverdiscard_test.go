package nodeplane

import (
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// A DISCARD KEEPING ITS CHECKOUT IS HANDED ONLY TO A PROCESS AT ITS WIRE (#1688): one a version behind
// would drop the asking unread and discard the checkout a recovery starts on, so it is never handed
// the discard, and its caller is told which wire it needs; one at it is handed it with its asking.
func TestADiscardKeepingItsCheckoutIsHandedOnlyToAProcessAtItsWire(t *testing.T) {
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

	discard := nodeapi.WorkspaceCommand{Workspace: "w1", Volume: "workspace-w1", Store: "ceph:fsid/pool",
		Generations: []string{strings.Repeat("d", 32)}, KeepVolume: true}

	send := func() chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceDiscard, discard,
				WorkspaceDispatch{Provider: config.ProviderFirecracker})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register("behind", nodeapi.VersionDiscardKeepVolume-1)
	answered := send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "behind"); err != nil || took {
		t.Fatalf("a process a version behind was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "this command needs "+strconv.Itoa(nodeapi.VersionDiscardKeepVolume)) {
		t.Fatalf("a discard keeping its checkout a process a version behind was not handed answered %+v, want its "+
			"wire named", res)
	}

	register("at", nodeapi.VersionDiscardKeepVolume)
	answered = send()

	cmd, took, err := p.Poll(t.Context(), "n1", "at")
	if err != nil || !took || cmd.Workspace == nil || !cmd.Workspace.KeepVolume {
		t.Fatalf("a process at the wire polled %+v, %t, %v, want the discard keeping its checkout", cmd, took, err)
	}

	if err := p.Result("n1", "at", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the discard answered %+v", res)
	}

	// ONE QUEUED FOR A PROCESS AT THE WIRE IS NEVER HANDED TO AN OLDER ONE THAT REPLACED IT before it
	// was taken.
	answered = send()

	register("older", nodeapi.VersionDiscardKeepVolume-1)

	if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
		t.Fatalf("an older process that replaced the one at the wire was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK ||
		!strings.Contains(res.Error, "this command needs "+strconv.Itoa(nodeapi.VersionDiscardKeepVolume)) {
		t.Fatalf("a discard queued before an older process replaced its node answered %+v, want its wire named", res)
	}
}
