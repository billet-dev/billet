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

// WHAT A REFUSED BUILD SAYS NAMES WHAT ASKS FOR IT AGAIN BY ITS KIND, whole whatever its node said (#2402).
func TestARefusedBuildNamesWhatAsksAgainByItsKind(t *testing.T) {
	t.Parallel()

	for kind, want := range map[workspace.GoldenKind]string{
		workspace.GoldenBrowser:    "goldens build --browser --image img --vcpu 2 --memory 4GiB;",
		workspace.GoldenBase:       "goldens build --base --image img --vcpu 2 --memory 4GiB (adding the --ref",
		workspace.GoldenRepository: "goldens build --scope acme/app --image img --vcpu 2 --memory 4GiB --plain (adding",
		workspace.GoldenRunner:     "its tier's controller asks for it again;",
	} {
		got := refusedBuildDetail(&workspace.Golden{Kind: kind, Scope: "acme/app", Image: "img", VCPU: 2,
			Memory: 4 * config.GiB}, strings.Repeat("y", 4096))

		if !strings.Contains(got, want) || len(got) > maxGoldenDetail || !strings.HasSuffix(got, "yyy") {
			t.Errorf("a %s golden's refused build says %q, want %q and its cause, bounded", kind, got, want)
		}
	}
}
