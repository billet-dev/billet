package e2e

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

const (
	e2eRebuildYAML = e2eAppYAML + "rebuild: {when_changed: [compose.yaml]}\n"
	e2eRebuildHead = "2222222222222222222222222222222222222222"
)

// rebuildAccess is the suite's build access whose repository opts in to its golden's rebuild,
// its default branch at a commit a test moves, and which says what changed on it.
type rebuildAccess struct {
	buildTokenAccess

	mu    sync.Mutex
	head  string
	files []string
}

// rebuildClock is the rebuild loop's clock, which the test moves past a poll so the loop asks
// again only when the test says.
type rebuildClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *rebuildClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.at
}

func (c *rebuildClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.at = c.at.Add(d)
}

func (a *rebuildAccess) at(head string, files ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.head, a.files = head, files
}

func (a *rebuildAccess) ReadGoldenFile(context.Context, string, string) (github.GoldenFile, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	return github.GoldenFile{RepositoryID: 7777, Repository: "acme/test", Commit: a.head,
		Raw: []byte(e2eRebuildYAML), Found: true}, nil
}

func (a *rebuildAccess) ChangesSince(_ context.Context, repository string, repositoryID int64, base, _ string) (
	github.HeadChanges, error,
) {
	a.mu.Lock()
	defer a.mu.Unlock()

	return github.HeadChanges{RepositoryID: repositoryID, Repository: repository, Head: a.head,
		ETag: `"` + a.head + `"`, Compared: base != a.head, Files: a.files}, nil
}

// A REPOSITORY'S GOLDEN IS REBUILT THROUGH THE WHOLE WIRE (#1588): with rebuilds on, a change
// on its default branch to a path its declaration watches owes a rebuild, which the rebuild
// loop asks once; the workspace controller builds it over the real plane, node client and
// node runtime like any golden, and once it is published the golden it replaced is retired.
func TestARepositorysGoldenIsRebuiltThroughTheWholeWire(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}
	access := &rebuildAccess{}
	access.at(e2eAppCommit)

	clock := &rebuildClock{at: time.Now()}

	s := newStack(t, append(workspaceStackOpts(host, gate), withWriteAccess(access),
		withRebuilds(workspacectl.WithRebuildClock(clock.now)),
		withAlsoConfigure(func(c *config.Config) {
			c.Server.Workspaces.Goldens = &config.WorkspaceGoldensConfig{Rebuild: true, Poll: "1m",
				MinInterval: "0s"}
		}))...)
	stop := s.run(t)
	defer stop()

	first, err := s.scheduler.Workspaces().BuildGolden(t.Context(), alloc.GoldenBuildRequest{Scope: "acme/test",
		Image: workspaceImage, VCPU: workspaceVCPU, Memory: workspaceMemory, RequestedBy: "e2e"},
		workspacectl.DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	if first.Rebuild == "" {
		t.Fatal("the golden recorded no rebuild")
	}

	if got := awaitGoldenState(t, s, first.ID, workspace.GoldenPublished, workspace.GoldenFailed); got.State !=
		workspace.GoldenPublished {
		t.Fatalf("the first golden is %s (%q)", got.State, got.Detail)
	}

	// THE DEFAULT BRANCH MOVES, changing a path the declaration watches, and the loop's clock
	// passes its poll, so whatever it read before is asked again.
	access.at(e2eRebuildHead, "compose.yaml", "README.md")
	clock.advance(2 * time.Minute)

	var row workspace.GoldenRebuild

	waitUntil(t, "the rebuild to be asked", func() bool {
		r, _, err := s.alloc.GoldenRebuildOf(t.Context(), 7777)
		if err != nil {
			t.Fatalf("GoldenRebuildOf: %v", err)
		}

		row = r

		return r.BuildingGolden != "" || r.LastGolden != ""
	})

	rebuilt := row.BuildingGolden
	if rebuilt == "" {
		rebuilt = row.LastGolden
	}

	got := awaitGoldenState(t, s, rebuilt, workspace.GoldenPublished, workspace.GoldenFailed)
	if got.State != workspace.GoldenPublished || got.ApplicationCommit != e2eRebuildHead ||
		!strings.Contains(got.RequestedBy, "rebuild of "+first.ID) {
		t.Fatalf("the rebuild is %s at %s, asked by %q (%q)", got.State, got.ApplicationCommit, got.RequestedBy,
			got.Detail)
	}

	awaitGoldenState(t, s, first.ID, workspace.GoldenRetired, workspace.GoldenRemoving, workspace.GoldenRemoved)

	waitUntil(t, "the rebuild to be settled", func() bool {
		r, _, err := s.alloc.GoldenRebuildOf(t.Context(), 7777)
		if err != nil {
			t.Fatalf("GoldenRebuildOf: %v", err)
		}

		row = r

		return r.LastOutcome == workspace.RebuildPublished
	})

	if row.LastGolden != rebuilt || row.BuildingGolden != "" || row.QueuedCommit != "" {
		t.Fatalf("the settled row is %+v", row)
	}
}
