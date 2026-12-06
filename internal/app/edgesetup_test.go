package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// A WORKSPACE'S SETUP IS SAID ONLY OF ONE THAT RUNS, AND ITS BASE ONLY FROM ITS GOLDEN
// (#1588): a running workspace from the base golden asks its guest; one from a repository's
// golden asks nothing; one whose golden cannot be read is never said to be the base's, and
// its running guest is asked, so what it says stands in for what the golden could not; and
// one that does not run says no setup.
func TestASetupIsSaidOnlyOfARunningWorkspace(t *testing.T) {
	t.Parallel()

	ctl, a, _, _ := baseController(t)

	base := publishedGolden(t, ctl, a, alloc.GoldenBuildRequest{Kind: workspace.GoldenBase, Image: "img", VCPU: 2,
		Memory: 4 * config.GiB, RequestedBy: "test"})
	own := publishedGolden(t, ctl, a, alloc.GoldenBuildRequest{Scope: "acme/web", RepositoryID: 7777, Image: "img",
		VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test"})

	asked := 0
	guest := api.SetupState{Read: apiwire.SetupRead, State: "not_asked", ReportedBy: apiwire.AgentReportedByGuest}
	e := &edgeWorkspaces{a: a, now: time.Now, setup: func(context.Context, workspace.Workspace) api.SetupState {
		asked++

		return guest
	}}

	unread := strings.Repeat("f", 32)

	for name, tc := range map[string]struct {
		golden   string
		running  bool
		fromBase bool
		asks     bool
	}{
		"running from the base":           {base.ID, true, true, true},
		"stopped from the base":           {base.ID, false, true, false},
		"running from its own":            {own.ID, true, false, false},
		"running from a golden unread":    {unread, true, false, true},
		"stopped from a golden unread":    {unread, false, false, false},
		"running from no golden recorded": {"", true, false, false},
	} {
		ws := workspace.Workspace{GoldenID: tc.golden, State: workspace.StateSuspended}
		if tc.running {
			ws.State, ws.CurrentCompute = workspace.StateRunning, "c1"
		}

		before := asked

		fromBase, state := e.SetupState(t.Context(), ws)
		if fromBase != tc.fromBase || (state != nil) != tc.asks || (asked > before) != tc.asks {
			t.Errorf("%s: from the base %t, state %+v, guest asked %t; want %t, asked %t", name, fromBase, state,
				asked > before, tc.fromBase, tc.asks)
		}

		if state != nil && *state != guest {
			t.Errorf("%s: said %+v, want the guest's %+v", name, *state, guest)
		}
	}
}
