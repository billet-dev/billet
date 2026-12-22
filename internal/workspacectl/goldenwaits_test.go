package workspacectl

import (
	"context"
	"errors"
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

	stuck := errors.New("the store is unreachable")

	for name, tc := range map[string]struct {
		unread nodeapi.WorkspaceResult
		lost   error
	}{
		"could not tell":    {},
		"a root unmeasured": {unread: nodeapi.WorkspaceResult{NothingStarted: true, NotAttempted: true, RootRefused: nodeapi.RootUnmeasured}},
		"no answer at all":  {lost: stuck},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			a, g, b, epoch := limitedBuildAt(t, alloc.StorageLimits{Deployment: int64(config.TiB)},
				nodeapi.VersionGoldenRootHold)

			answer := nodeapi.CommandResult{Error: stuck.Error(), Workspace: &tc.unread}
			w := &fingerprintWire{answer: func(nodeapi.CommandKind) (nodeapi.CommandResult, bool) { return answer, true },
				lost: tc.lost}
			c := holdController(t, a, epoch, nodeapi.VersionGoldenRootHold, w)

			now := time.Now()
			c.Computes.now = func() time.Time { return now }

			ask := func() int {
				t.Helper()

				b, err := a.WorkspaceCompute(ctx, b.ID)
				if err != nil {
					t.Fatal(err)
				}

				if err := c.launchBuild(ctx, g, b); err != nil && !strings.Contains(err.Error(), "did not answer whether") &&
					!errors.Is(err, stuck) {
					t.Fatalf("launchBuild: %v", err)
				}

				return len(w.asked)
			}

			asked := ask()
			if asked != 1 {
				t.Fatalf("the build was asked %d times, want once", asked)
			}

			// AND PAST THE WIDTH OF A SHIFT, where an unbounded doubling would wrap to no wait at all.
			waits := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second,
				160 * time.Second}
			for len(waits) < 80 {
				waits = append(waits, 5*time.Minute)
			}

			for _, wait := range waits {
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
			w.lost = nil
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
	brief := strings.Index(got.Detail, "a brief fault")
	why := strings.Index(got.Detail, "rbd: exit status 22")

	if command < 0 || brief < 0 || why < command {
		t.Errorf("the refused golden says %q, want that it may have been brief, the command, then why", got.Detail)
	}
}

// A BUILD NOT ATTEMPTED FOR ITS HOST'S OWN REASON WAITS FOR NOTHING IT COULD NOT SAY (#2402): its golden stops saying
// so and it is asked again at the next pass, and one unread after it waits as long as if it had not come between.
func TestABuildNotAttemptedStopsSayingItWaits(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, g, b, epoch := limitedBuildAt(t, alloc.StorageLimits{Deployment: int64(config.TiB)},
		nodeapi.VersionGoldenRootHold)

	unread := nodeapi.CommandResult{Error: "hung", Workspace: &nodeapi.WorkspaceResult{}}
	busy := nodeapi.CommandResult{Error: "draining", Workspace: &nodeapi.WorkspaceResult{NotAttempted: true}}
	answer := unread
	w := &fingerprintWire{answer: func(nodeapi.CommandKind) (nodeapi.CommandResult, bool) { return answer, true }}
	c := holdController(t, a, epoch, nodeapi.VersionGoldenRootHold, w)

	now := time.Now()
	c.Computes.now = func() time.Time { return now }

	// ask asks once, and says whether its host was asked and what its golden says after.
	ask := func(res nodeapi.CommandResult) (bool, string) {
		t.Helper()

		answer = res
		before := len(w.asked)

		b, err := a.WorkspaceCompute(ctx, b.ID)
		if err != nil {
			t.Fatal(err)
		}

		if err := c.launchBuild(ctx, g, b); err != nil && !strings.Contains(err.Error(), "did not answer whether") {
			t.Fatalf("launchBuild: %v", err)
		}

		got, err := a.Golden(ctx, g.ID)
		if err != nil || got.State != workspace.GoldenBuilding {
			t.Fatalf("the golden is %s (%v), want still building", got.State, err)
		}

		return len(w.asked) > before, got.Detail
	}

	if asked, said := ask(unread); !asked || !strings.Contains(said, "hung") {
		t.Fatalf("an unread build was asked %t and says %q", asked, said)
	}

	now = now.Add(5 * time.Second)

	for i := range 2 {
		if asked, said := ask(busy); !asked || said != "" {
			t.Errorf("pass %d: a build not attempted was asked %t and says %q, want asked, saying nothing", i, asked, said)
		}
	}

	if asked, _ := ask(unread); !asked {
		t.Fatal("the build was held after its host said why it was not attempted")
	}

	now = now.Add(10*time.Second - time.Millisecond)

	if asked, _ := ask(unread); asked {
		t.Error("the build's second unread answer was asked again within ten seconds")
	}

	// ONE WHOSE COMPUTE IS OPEN NO MORE IS FORGOTTEN.
	c.Forget(map[string]bool{b.ID: true})

	if len(c.notAttempted) != 1 {
		t.Errorf("an open build's asks were forgotten: %+v", c.notAttempted)
	}

	c.Forget(nil)

	if len(c.notAttempted) != 0 {
		t.Errorf("a closed build's asks are kept: %+v", c.notAttempted)
	}
}

// A PASS THAT ENDED SAYS NOTHING OF A BUILD'S HOST (#2402): no note, and no wait.
func TestAnEndedPassSaysNothingOfABuild(t *testing.T) {
	t.Parallel()

	a, g, b, epoch := limitedBuildAt(t, alloc.StorageLimits{Deployment: int64(config.TiB)},
		nodeapi.VersionGoldenRootHold)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	w := &fingerprintWire{answer: func(nodeapi.CommandKind) (nodeapi.CommandResult, bool) {
		cancel()

		return nodeapi.CommandResult{}, false
	}, after: context.Canceled}
	c := holdController(t, a, epoch, nodeapi.VersionGoldenRootHold, w)

	if err := c.launchBuild(ctx, g, b); !errors.Is(err, context.Canceled) {
		t.Fatalf("launchBuild = %v, want the pass's end", err)
	}

	if got, err := a.Golden(t.Context(), g.ID); err != nil || got.Detail != "" || len(c.notAttempted) != 0 {
		t.Errorf("after an ended pass the golden says %q (%v) and waits %+v, want neither", got.Detail, err,
			c.notAttempted)
	}
}
