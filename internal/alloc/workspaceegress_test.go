package alloc

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/workspace"
)

// A WORKSPACE ITS NODE CLOSED IS SAID SO, AND ONLY OF THAT VMM (#1484): recorded for its current
// compute from the node charged with it, kept since the first report, forgotten when that node says
// it is served, never from another node's report, and read as nothing once another compute is
// current.
func TestAWorkspaceItsNodeClosedIsSaidOfThatComputeAlone(t *testing.T) {
	now := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	a, epoch := newWorkspaceAllocator(t, WithClock(func() time.Time { return now }))
	g := publishedGolden(t, a, epoch)
	ws, c := runningWorkspace(t, a, g, "closed")
	ctx := t.Context()

	read := func() workspace.Workspace {
		t.Helper()

		got, err := a.Workspace(ctx, ws.ID)
		if err != nil {
			t.Fatal(err)
		}

		return got
	}

	closed := WorkspaceEgressReport{Closed: map[string]workspace.EgressClosedWhy{c.ID: workspace.EgressRulesUnrestored}}

	if err := a.RecordWorkspaceEgress(ctx, "another-node", closed); err != nil {
		t.Fatal(err)
	}

	if why, _ := new(read()).ClosedEgress(); why != "" {
		t.Fatalf("another node's report was recorded: %q", why)
	}

	if err := a.RecordWorkspaceEgress(ctx, c.Node, closed); err != nil {
		t.Fatal(err)
	}

	first := now

	now = now.Add(time.Hour)

	if err := a.RecordWorkspaceEgress(ctx, c.Node, closed); err != nil {
		t.Fatal(err)
	}

	got := read()

	why, since := got.ClosedEgress()
	if !strings.Contains(why, "could not be put back") || since != ts(first) {
		t.Fatalf("the workspace says %q since %q, want its rules not put back since %s", why, since, ts(first))
	}

	// ANOTHER COMPUTE CURRENT reads nothing of this one's closure.
	moved := got
	moved.CurrentCompute = strings.Repeat("f", 32)

	if why, _ := moved.ClosedEgress(); why != "" {
		t.Fatalf("a workspace on another compute says %q", why)
	}

	if err := a.RecordWorkspaceEgress(ctx, "another-node", WorkspaceEgressReport{Served: []string{c.ID}}); err != nil {
		t.Fatal(err)
	}

	if why, _ := new(read()).ClosedEgress(); why == "" {
		t.Fatal("another node's word that it is served forgot the closure")
	}

	if err := a.RecordWorkspaceEgress(ctx, c.Node, WorkspaceEgressReport{Served: []string{c.ID}}); err != nil {
		t.Fatal(err)
	}

	if got := read(); got.EgressClosed != "" || got.EgressClosedSince != "" || got.EgressClosedCompute != "" {
		t.Fatalf("a served workspace still records %q since %q of %q", got.EgressClosed, got.EgressClosedSince,
			got.EgressClosedCompute)
	}
}

// A REPORT THAT IS NOT ONE IS REFUSED WHOLE (#1484): a reason outside the closed set, a compute that
// is not one, or one both closed and served.
func TestAWorkspaceEgressReportThatIsNotOneIsRefused(t *testing.T) {
	t.Parallel()

	id := strings.Repeat("a", 32)

	for name, r := range map[string]WorkspaceEgressReport{
		"a reason billet does not know": {Closed: map[string]workspace.EgressClosedWhy{id: "flushed"}},
		"no compute":                    {Served: []string{"../etc"}},
		"closed and served":             {Closed: map[string]workspace.EgressClosedWhy{id: workspace.EgressRecordUnread}, Served: []string{id}},
	} {
		if err := r.Validate(); !errors.Is(err, ErrWorkspaceEgressReport) {
			t.Errorf("%s: answered %v, want it refused", name, err)
		}
	}

	if err := (WorkspaceEgressReport{Closed: map[string]workspace.EgressClosedWhy{id: workspace.EgressRecordUnread}}).Validate(); err != nil {
		t.Errorf("a report that is one was refused: %v", err)
	}
}
