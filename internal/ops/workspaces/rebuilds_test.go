package workspaces

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// AN OPERATOR SEES EACH REPOSITORY'S REBUILDS BY ITS NEWEST GOLDEN (#1588): one built from a
// declaration is watched with what it declared; one whose newest is of its image alone is not,
// though an older one was built from a declaration; a row whose repository has no such golden
// is still shown; and the policy says whether any of it is acted on.
func TestAnOperatorSeesEachRepositorysRebuilds(t *testing.T) {
	t.Parallel()

	const rebuild = `{"when_changed":["go.sum"],"every":604800000000000}`

	published := []workspace.Golden{
		{ID: "a1", Kind: workspace.GoldenRepository, Scope: "acme/app", RepositoryID: 1, Application: "{}",
			PublishedAt: "2026-12-01T00:00:00.000000000Z"},
		{ID: "a2", Kind: workspace.GoldenRepository, Scope: "acme/app", RepositoryID: 1, Application: "{}",
			Rebuild: rebuild, PublishedAt: "2026-12-02T00:00:00.000000000Z"},
		{ID: "p1", Kind: workspace.GoldenRepository, Scope: "acme/plain", RepositoryID: 2, Application: "{}",
			Rebuild: rebuild, PublishedAt: "2026-12-01T00:00:00.000000000Z"},
		{ID: "p2", Kind: workspace.GoldenRepository, Scope: "acme/plain", RepositoryID: 2,
			PublishedAt: "2026-12-03T00:00:00.000000000Z"},
		{ID: "b1", Kind: workspace.GoldenBase, Scope: workspace.BaseScope("img"), Application: "",
			PublishedAt: "2026-12-03T00:00:00.000000000Z"},
	}
	rows := []workspace.GoldenRebuild{
		{RepositoryID: 1, Scope: "acme/app", Head: strings.Repeat("2", 40), QueuedCommit: strings.Repeat("2", 40),
			QueuedReason: workspace.RebuildChanged, QueuedAt: "2026-12-07T00:00:00Z"},
		{RepositoryID: 3, Scope: "acme/gone", LastOutcome: workspace.RebuildFailed, LastGolden: "g9",
			LastDetail: "golden g9 is failed: build", LastAt: "2026-12-06T00:00:00Z"},
	}

	views := rebuildViews(published, rows)

	if len(views) != 2 || views[0].Repository != "acme/app" || views[0].Golden != "a2" ||
		views[0].Declared != rebuild || views[0].Row == nil || views[1].Repository != "acme/gone" ||
		views[1].Golden != "" {
		t.Fatalf("views = %+v", views)
	}

	var on bytes.Buffer
	printRebuilds(&on, config.GoldenSettings{Rebuild: true, Poll: 5 * time.Minute, MinInterval: time.Hour,
		MaxConcurrentBuilds: 1}, views)

	for _, w := range []string{"Rebuilds are on", "every 5m0s", "at least 1h0m0s apart", "at most 1",
		"watches .billet/golden.yaml, go.sum; every 7d", "at 222222222222 (changed)",
		"failed g9 at 2026-12-06T00:00:00Z: golden g9 is failed: build"} {
		if !strings.Contains(on.String(), w) {
			t.Errorf("the listing does not say %q:\n%s", w, on.String())
		}
	}

	if strings.Contains(on.String(), "acme/plain") || strings.Contains(on.String(), "off by policy") {
		t.Errorf("the listing shows a golden of its image alone, or a policy that is on as off:\n%s", on.String())
	}

	var off bytes.Buffer
	printRebuilds(&off, config.GoldenSettings{}, views)

	if !strings.Contains(off.String(), "Rebuilds are off") || !strings.Contains(off.String(), "off by policy") {
		t.Errorf("with rebuilds off, the listing says:\n%s", off.String())
	}

	if got := describeRebuild("", true); !strings.Contains(got, "no rebuild") {
		t.Errorf("no rebuild is said %q", got)
	}

	if got := describeRebuild("{", true); got != "a rebuild that does not read" {
		t.Errorf("an unreadable rebuild is said %q", got)
	}
}
