package nodeplane

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// A START ASKED OF ITS PASSKEYS GOES ONLY TO A PROCESS AT VersionBrowserPasskeys (#2452): one below it
// would start its session and drop the question unread, so it is not handed it; one that asks nothing is.
func TestAPasskeysQuestionGoesOnlyToANodeThatAsks(t *testing.T) {
	t.Parallel()

	asking := aBrowserStart()
	asking.Browser.Passkeys = true

	older := recordingPlane(t, nodeapi.VersionBrowserPasskeys-1)
	answered := sendWorkspace(t, older, nodeapi.CommandBrowserLaunch, asking)

	if cmd, took, err := older.Poll(t.Context(), "n1", "current"); err != nil || took {
		t.Fatalf("an older process was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") {
		t.Fatalf("the start an older process was not handed answered %+v", res)
	}

	for wire, body := range map[int]nodeapi.WorkspaceCommand{
		nodeapi.VersionBrowserPasskeys: asking, nodeapi.VersionBrowserPasskeys - 1: aBrowserStart(),
	} {
		p := recordingPlane(t, wire)
		answered := sendWorkspace(t, p, nodeapi.CommandBrowserLaunch, body)

		cmd, took, err := p.Poll(t.Context(), "n1", "current")
		if err != nil || !took || cmd.Workspace.Browser.Passkeys != body.Browser.Passkeys {
			t.Fatalf("a process at wire %d polled %+v, %t, %v", wire, cmd, took, err)
		}

		if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true,
			Workspace: &nodeapi.WorkspaceResult{}}); err != nil {
			t.Fatalf("result: %v", err)
		}

		if res := <-answered; !res.OK {
			t.Fatalf("the start delivered at wire %d answered %+v", wire, res)
		}
	}
}

// ONLY A START ASKS IT: a probe, a save or a read of hosts that does is refused before it is queued.
func TestOnlyAStartAsksOfPasskeys(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}))

	for kind, start := range map[nodeapi.CommandKind]nodeapi.BrowserStart{
		nodeapi.CommandBrowserProbe: {Session: aSession, Launch: "launch-1", Probe: &nodeapi.BrowserProbe{
			URL: "https://example.com/account", SignedIn: "#account", SignedOut: "#sign-in", Within: 15000}},
		nodeapi.CommandBrowserSave:  {Session: aSession, Launch: "launch-1", SaveWithin: 1000},
		nodeapi.CommandBrowserHosts: {Session: aSession, Launch: "launch-1"},
	} {
		start.Passkeys = true

		_, _, err := p.WorkspaceCommand(t.Context(), "n1", kind, nodeapi.WorkspaceCommand{Compute: aCompute,
			Browser: &start}, WorkspaceDispatch{})
		if err == nil || !strings.Contains(err.Error(), "alone") {
			t.Errorf("a %s asking of passkeys = %v, want it refused before it is queued", kind, err)
		}
	}
}
