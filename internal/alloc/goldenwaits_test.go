package alloc

import (
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// A GOLDEN SAYS IT WAITS ONLY WHILE IT IS BUILT AND ITS BUILDER HAS NOT STARTED (#2402): one that says nothing, one
// whose builder runs and one failed are no waiting golden, and a note never replaces why a golden failed.
func TestAGoldenWaitsOnlyWhileItsBuildHasNotStarted(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, _ := newWorkspaceAllocator(t, WithStorageLimits(StorageLimits{Deployment: int64(config.TiB)}))
	listStore(t, a, listingHostAt(t, a, GoldenRootHoldWireVersion), nil, nil)

	g, builder, epoch := launchedBuild(t, a, "one")

	waiting := func() []WaitingGolden {
		t.Helper()

		out, err := a.WaitingGoldens(ctx)
		if err != nil {
			t.Fatalf("WaitingGoldens: %v", err)
		}

		return out
	}

	if got := waiting(); len(got) != 0 {
		t.Fatalf("a golden that says nothing waits: %+v", got)
	}

	if err := a.NoteGoldenWaiting(ctx, g.ID, strings.Repeat("x", 4096), 5*time.Minute); err != nil {
		t.Fatalf("NoteGoldenWaiting: %v", err)
	}

	c, err := a.WorkspaceCompute(ctx, builder)
	if err != nil {
		t.Fatal(err)
	}

	got := waiting()
	if len(got) != 1 || got[0].ID != g.ID || got[0].Node != g.Node || got[0].VCPU != g.VCPU ||
		got[0].Memory != g.Memory || c.LaunchedAt == "" || got[0].Since.Format(time.RFC3339Nano) != c.LaunchedAt &&
		!strings.HasPrefix(c.LaunchedAt, got[0].Since.UTC().Format("2006-01-02T15:04:05")) {
		t.Fatalf("the goldens waiting are %+v, want this one since %s", got, c.LaunchedAt)
	}

	if d := got[0].Detail; len(d) > maxGoldenDetail || !strings.Contains(d, "goldens cancel "+g.ID) ||
		!strings.Contains(d, "every 5m0s") || !strings.Contains(d, "since "+c.LaunchedAt) {
		t.Errorf("it says %q, want since when, how often and how to end it, bounded", d)
	}

	// STARTED: it waits for nothing, whatever its golden still says.
	if _, err := a.MarkComputeRunning(ctx, builder, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	if got := waiting(); len(got) != 0 {
		t.Errorf("a golden whose builder runs waits: %+v", got)
	}

	if err := a.FailGolden(ctx, g.ID, workspace.GoldenBuilding, "why it failed"); err != nil {
		t.Fatalf("FailGolden: %v", err)
	}

	for _, why := range []string{"late", ""} {
		if err := a.NoteGoldenWaiting(ctx, g.ID, why, time.Minute); err != nil {
			t.Fatalf("NoteGoldenWaiting(%q) of a failed golden: %v", why, err)
		}
	}

	if got, err := a.Golden(ctx, g.ID); err != nil || got.Detail != "why it failed" {
		t.Errorf("the failed golden says %q (%v), want why it failed", got.Detail, err)
	}
}

// WHAT A REFUSED BUILD SAYS NAMES WHAT ASKS FOR IT AGAIN BY ITS KIND, whole whatever its node said (#2402), and on one
// line; what a rebuild's record keeps of it still holds the start of why.
func TestARefusedBuildNamesWhatAsksAgainByItsKind(t *testing.T) {
	t.Parallel()

	for kind, want := range map[workspace.GoldenKind]string{
		workspace.GoldenBrowser: "goldens build --browser --image img --vcpu 2 --memory 4GiB: rbd",
		workspace.GoldenBase:    "goldens build --base --image img --vcpu 2 --memory 4GiB and any --ref",
		workspace.GoldenRepository: "goldens build --scope acme/app --image img --vcpu 2 --memory 4GiB --plain (for " +
			"repository id 7777, which that name must still name) and any --ref",
		workspace.GoldenRunner: "its tier's controller asks for another: rbd",
	} {
		g := &workspace.Golden{ID: strings.Repeat("a", workspace.IDLength), Kind: kind, Scope: "acme/app", Image: "img",
			RepositoryID: 7777, VCPU: 2, Memory: 4 * config.GiB, State: workspace.GoldenFailed}
		got := refusedBuildDetail(g, "rbd:\n\texit \x1b[1mstatus 22\n"+strings.Repeat("y", 4096))

		if !strings.Contains(got, want) || !strings.Contains(got, "rbd: exit [1mstatus 22 yyy") ||
			len(got) > maxGoldenDetail {
			t.Errorf("a %s golden's refused build says %q, want %q and its cause on one line, bounded", kind, got, want)
		}

		if kept := boundDetail("golden " + g.ID + " is failed: " + got); !strings.Contains(kept, "status 22") {
			t.Errorf("a %s golden's rebuild keeps %q, want the start of why", kind, kept)
		}
	}
}

// WHO ASKED FOR A GOLDEN IS NOT TOLD WHAT ITS HOST SAID, NOR AN OPERATOR'S COMMAND (#2402), of a build its node
// refused; any other failure is said as it is.
func TestARequesterIsNotToldWhatARefusedBuildsHostSaid(t *testing.T) {
	t.Parallel()

	g := &workspace.Golden{Kind: workspace.GoldenRepository, Scope: "acme/app"}
	refused := &workspace.Compute{Phase: workspace.PhaseRefused, Detail: "/dev/rbd7 on host-9"}
	g.Detail = refusedBuildDetail(g, refused.Detail)

	if got := requesterDetail(g, refused); strings.Contains(got, "host-9") || strings.Contains(got, "goldens build") ||
		!strings.Contains(got, "an operator can see why") {
		t.Errorf("a refused build's requester is told %q, want neither its host's words nor a command", got)
	}

	g.Detail = "its warm-up exited 3"

	for _, phase := range []workspace.Phase{workspace.PhaseGone, workspace.PhaseRefused} {
		if got := requesterDetail(g, &workspace.Compute{Phase: phase}); got != g.Detail {
			t.Errorf("a build %s is told %q, want %q", phase, got, g.Detail)
		}
	}
}
