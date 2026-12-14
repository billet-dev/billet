package nodeplane

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// recordingPlane is a plane with one Firecracker node registered at version.
func recordingPlane(t *testing.T, version int) *Plane {
	t.Helper()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	node := releasedNode()
	node.Provider = config.ProviderFirecracker
	node.Version, node.MinVersion, node.Incarnation = version, nodeapi.MinVersion, "current"

	if _, err := p.Register(t.Context(), node); err != nil {
		t.Fatalf("register at %d: %v", version, err)
	}

	return p
}

// sendWorkspace queues a workspace command of kind to n1 and answers its result when it comes.
func sendWorkspace(t *testing.T, p *Plane, kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand,
) chan nodeapi.CommandResult {
	t.Helper()

	answered := make(chan nodeapi.CommandResult, 1)

	go func() {
		res, _, err := p.WorkspaceCommand(t.Context(), "n1", kind, body, WorkspaceDispatch{})
		if err != nil {
			res.Error = err.Error()
		}

		answered <- res
	}()

	waitForQueued(t, p, "n1")

	return answered
}

// A RECORDING START AND THE READ OF ITS RECORD GO ONLY TO A PROCESS AT
// VersionBrowserRecordHosts (#1587): one below it decodes a start leniently and would record
// nothing in silence, so it is handed neither, and each says it was not delivered; one at it
// takes both whole.
func TestARecordingGoesOnlyToANodeThatRecords(t *testing.T) {
	t.Parallel()

	recording := aBrowserStart()
	recording.Browser.RecordHosts = true
	read := nodeapi.WorkspaceCommand{Compute: aCompute, Browser: &nodeapi.BrowserStart{Session: aSession,
		Launch: "launch-1"}}

	for _, c := range []struct {
		kind nodeapi.CommandKind
		body nodeapi.WorkspaceCommand
	}{{nodeapi.CommandBrowserLaunch, recording}, {nodeapi.CommandBrowserHosts, read}} {
		older := recordingPlane(t, nodeapi.VersionBrowserRecordHosts-1)
		answered := sendWorkspace(t, older, c.kind, c.body)

		if cmd, took, err := older.Poll(t.Context(), "n1", "current"); err != nil || took {
			t.Fatalf("a process below the recording's wire was handed %s, %t, %v", cmd.Kind, took, err)
		}

		if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") {
			t.Fatalf("the %s an older process was not handed answered %+v, want not delivered", c.kind, res)
		}

		current := recordingPlane(t, nodeapi.VersionBrowserRecordHosts)
		answered = sendWorkspace(t, current, c.kind, c.body)

		cmd, took, err := current.Poll(t.Context(), "n1", "current")
		if err != nil || !took || cmd.Kind != c.kind || cmd.Workspace.Browser == nil ||
			cmd.Workspace.Browser.RecordHosts != c.body.Browser.RecordHosts {
			t.Fatalf("a process at the recording's wire polled %+v, %t, %v, want the %s", cmd, took, err, c.kind)
		}

		if err := current.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true,
			Workspace: &nodeapi.WorkspaceResult{}}); err != nil {
			t.Fatalf("result: %v", err)
		}

		if res := <-answered; !res.OK {
			t.Fatalf("the delivered %s answered %+v", c.kind, res)
		}
	}

	// A START THAT RECORDS NOTHING IS NOT HELD TO IT: an older process still takes it.
	older := recordingPlane(t, nodeapi.VersionBrowserRecordHosts-1)
	answered := sendWorkspace(t, older, nodeapi.CommandBrowserLaunch, aBrowserStart())

	cmd, took, err := older.Poll(t.Context(), "n1", "current")
	if err != nil || !took || cmd.Kind != nodeapi.CommandBrowserLaunch {
		t.Fatalf("an older process was not handed a start that records nothing: %+v, %t, %v", cmd, took, err)
	}

	if err := older.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true,
		Workspace: &nodeapi.WorkspaceResult{}}); err != nil {
		t.Fatalf("result: %v", err)
	}

	<-answered
}
