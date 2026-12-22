package workspacectl

import (
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// A BUILD ITS HOST CANNOT SAY OF IS ASKED LESS AND LESS OFTEN, NEVER FAILED, AND SAYS SO ON ITS GOLDEN (#2402): five
// seconds, doubling to five minutes; and once its host answers it started, its golden
// says nothing more. Both answers that could not tell are paced: none of the closed words, and a root unmeasured.
func TestABuildItsHostCannotSayOfIsPacedAndSaid(t *testing.T) {
	t.Parallel()

	for name, unread := range map[string]nodeapi.WorkspaceResult{
		"could not tell":    {},
		"a root unmeasured": {NothingStarted: true, NotAttempted: true, RootRefused: nodeapi.RootUnmeasured},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			a, g, b, epoch := limitedBuildAt(t, alloc.StorageLimits{Deployment: int64(config.TiB)},
				nodeapi.VersionGoldenRootHold)

			answer := nodeapi.CommandResult{Error: "the store is unreachable", Workspace: &unread}
			w := &fingerprintWire{answer: func(nodeapi.CommandKind) (nodeapi.CommandResult, bool) { return answer, true }}
			c := holdController(t, a, epoch, nodeapi.VersionGoldenRootHold, w)

			now := time.Now()
			c.Computes.now = func() time.Time { return now }

			ask := func() int {
				t.Helper()

				b, err := a.WorkspaceCompute(ctx, b.ID)
				if err != nil {
					t.Fatal(err)
				}

				if err := c.launchBuild(ctx, g, b); err != nil && !strings.Contains(err.Error(), "did not answer whether") {
					t.Fatalf("launchBuild: %v", err)
				}

				return len(w.asked)
			}

			asked := ask()
			if asked != 1 {
				t.Fatalf("the build was asked %d times, want once", asked)
			}

			for _, wait := range []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second,
				80 * time.Second, 160 * time.Second, 5 * time.Minute, 5 * time.Minute} {
				now = now.Add(wait - time.Millisecond)

				if n := ask(); n != asked {
					t.Fatalf("the build was asked again within %s", wait)
				}

				now = now.Add(time.Millisecond)

				if n := ask(); n != asked+1 {
					t.Fatalf("the build was not asked again after %s", wait)
				}

				asked++
			}

			got, err := a.Golden(ctx, g.ID)
			if err != nil || got.State != workspace.GoldenBuilding || !strings.Contains(got.Detail,
				"billet workspaces goldens cancel "+g.ID) || !strings.Contains(got.Detail, "the store is unreachable") {
				t.Fatalf("the golden is %s saying %q (%v), want it building, how to end it and why", got.State,
					got.Detail, err)
			}

			if waiting, err := a.WaitingGoldens(ctx); err != nil || len(waiting) != 1 || waiting[0].ID != g.ID {
				t.Errorf("the goldens waiting are %+v (%v), want this one", waiting, err)
			}

			// AND ITS HOST ANSWERS IT STARTED.
			answer = nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}
			now = now.Add(5 * time.Minute)

			if n := ask(); n != asked+1 {
				t.Fatal("the build was not asked again after its wait")
			}

			if got, err := a.Golden(ctx, g.ID); err != nil || got.State != workspace.GoldenBuilding || got.Detail != "" {
				t.Errorf("the started build's golden is %s saying %q (%v), want it building, saying nothing", got.State,
					got.Detail, err)
			}
		})
	}
}

// A BUILD ITS HOST REFUSED FAILS ITS GOLDEN AT ONCE, THE COMMAND THAT ASKS AGAIN BEFORE WHY (#2402).
func TestARefusedBuildSaysWhatAsksForItAgain(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, g, b, epoch := limitedBuildAt(t, alloc.StorageLimits{Deployment: int64(config.TiB)},
		nodeapi.VersionGoldenRootHold)
	w := &fingerprintWire{answer: func(nodeapi.CommandKind) (nodeapi.CommandResult, bool) {
		return nodeapi.CommandResult{Error: "rbd: exit status 22", Workspace: &nodeapi.WorkspaceResult{
			NothingStarted: true}}, true
	}}

	if err := holdController(t, a, epoch, nodeapi.VersionGoldenRootHold, w).launchBuild(ctx, g, b); err != nil {
		t.Fatalf("launchBuild: %v", err)
	}

	got, err := a.Golden(ctx, g.ID)
	if err != nil || got.State != workspace.GoldenFailed {
		t.Fatalf("the refused golden is %s (%v), want failed", got.State, err)
	}

	command := strings.Index(got.Detail, "billet workspaces goldens build --scope acme/app --image "+netImage)
	brief := strings.Index(got.Detail, "briefly at fault")
	why := strings.Index(got.Detail, "rbd: exit status 22")

	if command < 0 || brief < 0 || why < command {
		t.Errorf("the refused golden says %q, want that it may have been brief, the command, then why", got.Detail)
	}
}
