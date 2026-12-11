package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guestsetup"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// A WORKSPACE'S SETUP IS SAID ONLY OF ONE THAT RUNS, AND ITS BASE ONLY FROM ITS GOLDEN
// (#1588): a running workspace from the base golden asks its guest; one from a repository's
// golden asks nothing; one whose golden cannot be read is never said to be the base's, and
// its running guest is asked, so what it says stands in for what the golden could not; one
// that does not run says no setup; and a fork, its source's copy, is never the base's and
// asks nothing.
func TestASetupIsSaidOnlyOfARunningWorkspace(t *testing.T) {
	t.Parallel()

	ctl, a, _, _ := baseController(t)

	base := publishedGolden(t, ctl, a, alloc.GoldenBuildRequest{Kind: workspace.GoldenBase, Image: "img@g1", VCPU: 2,
		Memory: 4 * config.GiB, RequestedBy: "test"})
	own := publishedGolden(t, ctl, a, alloc.GoldenBuildRequest{Scope: "acme/web", RepositoryID: 7777, Image: "img@g1",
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
		"a fork running from the base":    {base.ID, true, false, false},
	} {
		ws := workspace.Workspace{GoldenID: tc.golden, State: workspace.StateSuspended}
		if strings.HasPrefix(name, "a fork") {
			ws.ForkedFrom = strings.Repeat("a", 32)
		}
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

// A SETUP'S READ IS SHARED AND BOUNDED AS AN AGENT'S IS (#1588): reads of one compute within
// its freshness ask its guest once, over the setup's own stream; and one its guest did not
// answer is kept past that, so a show polled asks a guest that holds its stream rarely.
func TestASetupsReadIsSharedAndBackedOff(t *testing.T) {
	t.Parallel()

	line, err := guestsetup.Record{State: guestsetup.StateRan, Commit: strings.Repeat("c", 40)}.Encode()
	if err != nil {
		t.Fatal(err)
	}

	running := workspace.Workspace{State: workspace.StateRunning, CurrentCompute: "c1"}
	computes := checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}

	answering := &agentPlane{answer: string(line)}
	r := newSetupReader(computes, answering)

	for range 3 {
		if got := r.read(t.Context(), running); got.Read != apiwire.SetupRead || got.State != "ran" {
			t.Fatalf("the setup read %+v, want ran", got)
		}
	}

	answering.mu.Lock()
	opens := answering.opens
	answering.mu.Unlock()

	if len(opens) != 1 || opens[0].Kind != nodeapi.StreamWorkspaceSetup || opens[0].Compute != "c1" {
		t.Fatalf("three reads within its freshness opened %+v, want one setup stream to c1", opens)
	}

	// UNREACHABLE, KEPT PAST ITS FRESHNESS: asked again only once its back-off has passed.
	now := time.Now()
	refusing := &agentPlane{err: errors.New("the node did not answer")}
	backed := newSetupReader(computes, refusing)
	backed.now = func() time.Time { return now }

	if got := backed.read(t.Context(), running); got.Read != apiwire.SetupUnknown ||
		got.Why != apiwire.AgentWhyUnreachable {
		t.Fatalf("a read the node refused is %+v, want unknown, unreachable", got)
	}

	now = now.Add(2 * agentReadFresh)

	if got := backed.read(t.Context(), running); got.Why != apiwire.AgentWhyUnreachable {
		t.Fatalf("a read within its back-off is %+v, want the unreachable kept", got)
	}

	refusing.mu.Lock()
	asked := len(refusing.opens)
	refusing.mu.Unlock()

	if asked != 1 {
		t.Fatalf("an unreachable guest was asked %d times within its back-off, want once", asked)
	}
}
