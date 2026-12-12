package alloc

import (
	"errors"
	"slices"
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
	other, oc := runningWorkspace(t, a, g, "beside")
	ctx := t.Context()

	// ANOTHER WORKSPACE ON THE SAME NODE, closed for a reason of its own, which nothing said of c's
	// compute may touch.
	if err := a.RecordWorkspaceEgress(ctx, oc.Node, WorkspaceEgressReport{
		Closed: map[string]workspace.EgressClosedWhy{oc.ID: workspace.EgressRecordUnread},
	}); err != nil {
		t.Fatal(err)
	}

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

	// ITS REASON CHANGES ON THE SAME COMPUTE: recorded, and still since the first report.
	if err := a.RecordWorkspaceEgress(ctx, c.Node, WorkspaceEgressReport{
		Closed: map[string]workspace.EgressClosedWhy{c.ID: workspace.EgressRulesUnproved},
	}); err != nil {
		t.Fatal(err)
	}

	got := read()

	why, since := got.ClosedEgress()
	if !strings.Contains(why, "could not prove") || since != ts(first) {
		t.Fatalf("the workspace says %q since %q, want its rules unproved since %s", why, since, ts(first))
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

	beside, err := a.Workspace(ctx, other.ID)
	if err != nil {
		t.Fatal(err)
	}

	if why, since := beside.ClosedEgress(); !strings.Contains(why, "could not read") || since != ts(first) {
		t.Fatalf("the workspace beside says %q since %q, want its own closure untouched", why, since)
	}
}

// A REPORT THAT IS NOT ONE IS REFUSED WHOLE (#1484): a reason outside the closed set, a compute that
// is not one, or one both closed and served.
func TestAWorkspaceEgressReportThatIsNotOneIsRefused(t *testing.T) {
	t.Parallel()

	id := strings.Repeat("a", 32)

	for name, r := range map[string]WorkspaceEgressReport{
		"a reason billet does not know":    {Closed: map[string]workspace.EgressClosedWhy{id: "flushed"}},
		"no compute":                       {Served: []string{"../etc"}},
		"closed and served":                {Closed: map[string]workspace.EgressClosedWhy{id: workspace.EgressRecordUnread}, Served: []string{id}},
		"a closed compute that is not one": {Closed: map[string]workspace.EgressClosedWhy{"../etc": workspace.EgressRecordUnread}},
		"past its bound":                   {Served: slices.Repeat([]string{id}, MaxWorkspaceEgressReport+1)},
	} {
		if err := r.Validate(); !errors.Is(err, ErrWorkspaceEgressReport) {
			t.Errorf("%s: answered %v, want it refused", name, err)
		}
	}

	if err := (WorkspaceEgressReport{Closed: map[string]workspace.EgressClosedWhy{id: workspace.EgressRecordUnread}}).Validate(); err != nil {
		t.Errorf("a report that is one was refused: %v", err)
	}

	// AND THE WRITER ITSELF REFUSES ONE, never only its caller.
	a, _ := newWorkspaceAllocator(t)
	if err := a.RecordWorkspaceEgress(t.Context(), "n1", WorkspaceEgressReport{
		Closed: map[string]workspace.EgressClosedWhy{id: "flushed"},
	}); !errors.Is(err, ErrWorkspaceEgressReport) {
		t.Errorf("the writer recorded a report that is not one: %v", err)
	}
}
