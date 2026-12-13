package node

import (
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// A RECORDING SESSION IS STARTED RECORDING, AND ITS HOSTS ARE READ FROM ITS RUNNING LAUNCH
// (#1587): the engine is asked to record, a hosts command is asked of the launch the session
// runs and answered as the engine kept it, an engine that records none is answered
// unrecorded, and one no longer running is an error, never an empty record.
func TestARecordingSessionsHostsAreReadFromItsLaunch(t *testing.T) {
	t.Parallel()

	engine := &fakeEngine{recorded: guestbrowser.RecordedHosts{
		Hosts:        []guestbrowser.RecordedHost{{Host: "www.example.com", Requests: 3, Answered: true}},
		NotHostnames: 2,
	}}
	r, launch := profilingRunner(t, newBrowsingHost(t, engine))
	launch.Browser.RecordHosts = true

	started := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false)
	if !started.OK || started.Workspace.Browser == nil || started.Workspace.Browser.HostsUnrecorded != "" {
		t.Fatalf("the recording launch answered %+v (%s)", started.Workspace.Browser, started.Error)
	}

	engine.mu.Lock()
	records := slices.Clone(engine.records)
	engine.mu.Unlock()

	if !slices.Equal(records, []bool{true}) {
		t.Fatalf("the engine was asked to record %v; want one recording start", records)
	}

	hostsOf := saveOf(launch)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserHosts, hostsOf, false)
	if !res.OK || res.Workspace.Hosts == nil || res.Workspace.Hosts.Unrecorded != "" ||
		!slices.Equal(res.Workspace.Hosts.Hosts, []nodeapi.BrowserHost{{Host: "www.example.com", Requests: 3,
			Answered: true}}) || res.Workspace.Hosts.NotHostnames != 2 {
		t.Fatalf("the hosts answered %+v (%s)", res.Workspace.Hosts, res.Error)
	}

	engine.mu.Lock()
	of := slices.Clone(engine.hostsOf)
	engine.hostsErr = guestbrowser.ErrNotRecording
	engine.mu.Unlock()

	if len(of) != 1 || of[0] != started.Workspace.Browser.Launch {
		t.Errorf("the engine was asked the hosts of %v; want the session's launch %s", of,
			started.Workspace.Browser.Launch)
	}

	none := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserHosts, hostsOf, false)
	if !none.OK || none.Workspace.Hosts == nil || none.Workspace.Hosts.Unrecorded != nodeapi.HostsUnrecordedEngineTooOld {
		t.Errorf("a launch recording none answered %+v (%s); want unrecorded", none.Workspace.Hosts, none.Error)
	}

	engine.mu.Lock()
	engine.hostsErr = guestbrowser.ErrNotRunning
	engine.mu.Unlock()

	if gone := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserHosts, hostsOf, false); gone.OK ||
		gone.Workspace.Hosts != nil {
		t.Errorf("the hosts of a browser that no longer runs answered %+v; want an error", gone.Workspace.Hosts)
	}
}

// AN ENGINE TOO OLD TO RECORD IS STARTED WITHOUT, NEVER FAILED FOR IT, and the start says it
// records nothing.
func TestAnEngineTooOldToRecordIsStartedWithout(t *testing.T) {
	t.Parallel()

	engine := &fakeEngine{refuseRecord: true}
	r, launch := profilingRunner(t, newBrowsingHost(t, engine))
	launch.Browser.RecordHosts = true

	started := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false)
	if !started.OK || started.Workspace.Browser == nil ||
		started.Workspace.Browser.HostsUnrecorded != nodeapi.HostsUnrecordedEngineTooOld {
		t.Fatalf("a recording launch on an engine too old answered %+v (%s); want started, unrecorded",
			started.Workspace.Browser, started.Error)
	}

	engine.mu.Lock()
	records := slices.Clone(engine.records)
	engine.mu.Unlock()

	if !slices.Equal(records, []bool{true, false}) {
		t.Fatalf("the engine was asked %v; want a recording start, then one without", records)
	}
}
