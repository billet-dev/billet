package app

import (
	"context"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// A HOME'S STORAGE IS SAID OF A RUNNING WORKSPACE WITH A CEPHFS HOME (#1158): one that does not run
// is not asked; one whose guest has no such home says nothing; a guest that could not say is an
// unknown read, never a home that answers.
func TestAHomesStorageIsSaidOfARunningWorkspace(t *testing.T) {
	t.Parallel()

	running := workspace.Workspace{State: workspace.StateRunning, CurrentCompute: "c1"}

	for name, tc := range map[string]struct {
		ws     workspace.Workspace
		answer string
		want   *api.HomeStorageState
	}{
		"reconnected": {running, `{"state":"reconnected","at":"2026-12-23T15:02:54Z"}` + "\n",
			&api.HomeStorageState{Read: apiwire.HomeStorageRead, ReportedBy: apiwire.AgentReportedByGuest,
				State: apiwire.HomeStorageReconnected, At: "2026-12-23T15:02:54Z"}},
		"not answering": {running, `{"state":"not_answering","at":"2026-12-23T15:02:00Z"}` + "\n",
			&api.HomeStorageState{Read: apiwire.HomeStorageRead, ReportedBy: apiwire.AgentReportedByGuest,
				State: apiwire.HomeStorageNotAnswering, At: "2026-12-23T15:02:00Z"}},
		"answering": {running, `{"state":"answering"}` + "\n", &api.HomeStorageState{Read: apiwire.HomeStorageRead,
			ReportedBy: apiwire.AgentReportedByGuest, State: apiwire.HomeStorageAnswering}},
		"no such home": {running, `{"state":"none"}` + "\n", nil},
		"no record": {running, `{"state":"fine"}` + "\n", &api.HomeStorageState{Read: apiwire.HomeStorageUnknown,
			Why: apiwire.AgentWhyUnreadable, ReportedBy: apiwire.AgentReportedByGuest}},
		"no answer": {running, "", &api.HomeStorageState{Read: apiwire.HomeStorageUnknown,
			Why: apiwire.AgentWhyUnreachable, ReportedBy: apiwire.AgentReportedByGuest}},
		"suspended": {workspace.Workspace{State: workspace.StateSuspended, CurrentCompute: "c1"},
			`{"state":"answering"}` + "\n", nil},
		"no compute": {workspace.Workspace{State: workspace.StateRunning}, `{"state":"answering"}` + "\n", nil},
	} {
		e := &edgeWorkspaces{homeStorage: func(context.Context, workspace.Workspace) api.HomeStorageState {
			return parseHomeStorage(strings.NewReader(tc.answer))
		}}

		switch got := e.HomeStorage(t.Context(), tc.ws); {
		case (got == nil) != (tc.want == nil):
			t.Errorf("%s: said %+v, want %+v", name, got, tc.want)
		case got != nil && *got != *tc.want:
			t.Errorf("%s: said %+v, want %+v", name, *got, *tc.want)
		}
	}

	if got := (&edgeWorkspaces{}).HomeStorage(t.Context(), running); got == nil ||
		got.Read != apiwire.HomeStorageUnknown || got.Why != apiwire.AgentWhyNotOffered {
		t.Errorf("a control plane with no node wire said %+v, want unknown, not offered", got)
	}

	if r := newHomeStorageReader(nil, nil); r.kind != nodeapi.StreamWorkspaceHome || r.wait != homeStorageBound {
		t.Errorf("the reader asks %s within %s, want %s within %s", r.kind, r.wait, nodeapi.StreamWorkspaceHome,
			homeStorageBound)
	}
}
