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

	got := waiting()
	if len(got) != 1 || got[0].ID != g.ID || got[0].Node != g.Node || got[0].VCPU != g.VCPU ||
		got[0].Memory != g.Memory || ts(got[0].Since) != g.CreatedAt {
		t.Fatalf("the goldens waiting are %+v, want this one since %s", got, g.CreatedAt)
	}

	if d := got[0].Detail; len(d) > maxGoldenDetail || !strings.Contains(d, "goldens cancel "+g.ID) ||
		!strings.Contains(d, "every 5m0s") || !strings.Contains(d, "asked for at "+g.CreatedAt) {
		t.Errorf("it says %q, want since when, how often and how to end it, bounded", d)
	}

	// STARTED: it waits for nothing, its golden says so no more, and a note come late is no wait.
	if _, err := a.MarkComputeRunning(ctx, builder, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	if got, err := a.Golden(ctx, g.ID); err != nil || got.Detail != "" {
		t.Errorf("a golden whose builder runs says %q (%v), want nothing", got.Detail, err)
	}

	if err := a.NoteGoldenWaiting(ctx, g.ID, "late", time.Minute); err != nil {
		t.Fatalf("NoteGoldenWaiting: %v", err)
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
		workspace.GoldenBase:    "goldens build --base --image img --vcpu 2 --memory 4GiB and any network flags it had: rbd",
		workspace.GoldenRepository: "goldens build --scope acme/app --image img --vcpu 2 --memory 4GiB --plain (for " +
			"repository id 7777, which that name must still name) and any network flags it had: rbd",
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

// EACH FLAG A COMMAND CANNOT REPEAT IS NAMED ONLY WHERE ITS BUILD TAKES IT (#2402): a declaration's ref for an
// application's alone, and no operator's command at all for a developer's own deployment.
func TestWhatAsksAgainNamesOnlyWhatItsBuildTakes(t *testing.T) {
	t.Parallel()

	app := asksAgain(&workspace.Golden{Kind: workspace.GoldenRepository, Scope: "acme/app", Application: "{}"})
	if !strings.HasSuffix(app, " and any --ref and network flags it had") || strings.Contains(app, "--plain") {
		t.Errorf("an application's golden is asked again with %q, want its --ref named", app)
	}

	dev := asksAgain(&workspace.Golden{Kind: workspace.GoldenBrowser, Provider: config.ProviderDevDocker})
	if dev != "start billet dev browsers again" {
		t.Errorf("a developer's golden is asked again with %q", dev)
	}
}

// WHO ASKED FOR A GOLDEN IS NOT TOLD WHAT ITS HOST SAID, NOR AN OPERATOR'S COMMAND (#2402), of a build that never
// started, whichever way its node refused it; any other failure is said as it is.
func TestARequesterIsNotToldWhatARefusedBuildsHostSaid(t *testing.T) {
	const host = "/dev/rbd7 in ceph:fsid/cache"

	for name, tc := range map[string]struct {
		fail func(t *testing.T, a *Allocator, g workspace.Golden, b workspace.Compute) error
		said string
	}{
		"nothing started": {func(t *testing.T, a *Allocator, _ workspace.Golden, b workspace.Compute) error {
			t.Helper()

			return a.MarkComputeRefused(t.Context(), b.ID, b.Epoch, host, false)
		}, "its build did not start; an operator can see why"},
		"its root refused": {func(t *testing.T, a *Allocator, _ workspace.Golden, b workspace.Compute) error {
			t.Helper()

			_, err := a.RefuseGoldenBuildForRoot(t.Context(), b.ID, b.Epoch, "store_mismatch", RootRefusal{}, host)

			return err
		}, "its build did not start; an operator can see why"},
		"its build failed": {func(t *testing.T, a *Allocator, g workspace.Golden, _ workspace.Compute) error {
			t.Helper()

			return a.FailGolden(t.Context(), g.ID, workspace.GoldenBuilding, "its warm-up exited 3")
		}, "its warm-up exited 3"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			a, _ := newWorkspaceAllocator(t)
			registerApplicationBuilder(t, a)

			r, _, err := a.RecordGoldenRequest(ctx, asking(""))
			if err != nil {
				t.Fatal(err)
			}

			g, err := a.ApproveGoldenRequest(ctx, r.ID, rebuildRequest(t, appCommit), "ops")
			if err != nil {
				t.Fatal(err)
			}

			b, err := a.WorkspaceCompute(ctx, g.BuilderCompute)
			if err != nil {
				t.Fatal(err)
			}

			if err := tc.fail(t, a, g, b); err != nil {
				t.Fatalf("fail its build: %v", err)
			}

			if st, err := a.SettleGoldenRequest(ctx, r.ID); err != nil || st != workspace.GoldenRequestFailed {
				t.Fatalf("SettleGoldenRequest = %q (%v), want failed", st, err)
			}

			got, err := a.GoldenRequest(ctx, r.ID)
			if err != nil || !strings.Contains(got.Detail, tc.said) || strings.Contains(got.Detail, host) ||
				strings.Contains(got.Detail, "goldens build") {
				t.Errorf("its requester is told %q (%v), want %q and nothing of its host's", got.Detail, err, tc.said)
			}
		})
	}
}
