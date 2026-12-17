package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// A WORKSPACE'S STACK IS SAID ONLY OF ONE THAT RUNS FROM AN APPLICATION'S GOLDEN, ITS FORKS AMONG
// THEM (#518): its guest is asked; one from a golden with no application, or none recorded, asks
// nothing; one whose golden cannot be read is asked, its guest saying whether it has a stack; one
// that does not run says none; and a control plane with no node wire says it could not ask.
func TestAStackIsSaidOnlyOfARunningApplicationsWorkspace(t *testing.T) {
	t.Parallel()

	h := newAppBuild(t)
	app, _ := h.request(t)

	plain, _, err := h.a.RequestGoldenBuild(t.Context(), alloc.GoldenBuildRequest{Scope: "acme/web",
		RepositoryID: 7777, Image: "img@g1", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test"})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	asked := 0
	guest := api.StackState{Read: apiwire.StackRead, State: "failed", ReportedBy: apiwire.AgentReportedByGuest}
	e := &edgeWorkspaces{a: h.a, now: time.Now, stack: func(context.Context, workspace.Workspace) api.StackState {
		asked++

		return guest
	}}

	unread := strings.Repeat("f", 32)

	for name, tc := range map[string]struct {
		golden  string
		running bool
		fork    bool
		asks    bool
	}{
		"running from an application's":        {app.ID, true, false, true},
		"a fork running from an application's": {app.ID, true, true, true},
		"stopped from an application's":        {app.ID, false, false, false},
		"running from one with no application": {plain.ID, true, false, false},
		"running from a golden unread":         {unread, true, false, true},
		"running from no golden recorded":      {"", true, false, false},
	} {
		ws := workspace.Workspace{GoldenID: tc.golden, State: workspace.StateSuspended}
		if tc.fork {
			ws.ForkedFrom = strings.Repeat("a", 32)
		}

		if tc.running {
			ws.State, ws.CurrentCompute = workspace.StateRunning, "c1"
		}

		before := asked

		state := e.StackState(t.Context(), ws)
		if (state != nil) != tc.asks || (asked > before) != tc.asks {
			t.Errorf("%s: state %+v, guest asked %t; want asked %t", name, state, asked > before, tc.asks)
		}

		if state != nil && state.State != guest.State {
			t.Errorf("%s: said %+v, want the guest's %+v", name, *state, guest)
		}
	}

	none := &edgeWorkspaces{a: h.a, now: time.Now}

	state := none.StackState(t.Context(), workspace.Workspace{GoldenID: app.ID, State: workspace.StateRunning,
		CurrentCompute: "c1"})
	if state == nil || state.Read != apiwire.StackUnknown || state.Why != apiwire.AgentWhyNotOffered {
		t.Errorf("a control plane with no node wire said %+v, want unknown, not offered", state)
	}
}

// A GUEST'S STACK ANSWER IS READ STRICTLY (#518): its record whole, labelled the guest's; an answer
// that is no record is unreadable, and one never given unreachable, could-not-tell either way.
func TestAGuestsStackAnswerIsReadStrictly(t *testing.T) {
	t.Parallel()

	line := `{"state":"failed","services":{"api":"starting"},"seconds":1.5,"began":"2026-12-13T20:08:40Z",` +
		`"start":{"result":"exit-code","exit":"status 1","output":["stack: ERROR: no api/.env"]}}` + "\n"

	got := parseStack(strings.NewReader(line))
	if got.Read != apiwire.StackRead || got.State != "failed" || got.Services["api"] != "starting" ||
		got.Start == nil || got.Start.Exit != "status 1" || len(got.Start.Output) != 1 ||
		got.ReportedBy != apiwire.AgentReportedByGuest || got.Began != "2026-12-13T20:08:40Z" {
		t.Errorf("a stack's answer read as %+v (start %+v)", got, got.Start)
	}

	if got := parseStack(strings.NewReader(`{"state":"fine","seconds":1}` + "\n")); got.Read != apiwire.StackUnknown ||
		got.Why != apiwire.AgentWhyUnreadable {
		t.Errorf("an answer that is no record read as %+v, want unknown, unreadable", got)
	}

	if got := parseStack(strings.NewReader("")); got.Read != apiwire.StackUnknown ||
		got.Why != apiwire.AgentWhyUnreachable {
		t.Errorf("no answer read as %+v, want unknown, unreachable", got)
	}
}

// THE STACK'S READER ASKS OVER THE STACK'S OWN STREAM AND READS A STACK'S ANSWER (#518), never the
// setup's, within its own bound.
func TestTheStacksReaderAsksTheStacksStream(t *testing.T) {
	t.Parallel()

	r := newStackReader(nil, nil)
	if r.kind != nodeapi.StreamWorkspaceStack || r.wait != stackBound {
		t.Errorf("the stack's reader asks %s within %s, want %s within %s", r.kind, r.wait,
			nodeapi.StreamWorkspaceStack, stackBound)
	}

	if got := r.parse(strings.NewReader(`{"state":"healthy","seconds":3}` + "\n")); got.State != "healthy" {
		t.Errorf("the stack's reader read a stack's answer as %+v", got)
	}
}
