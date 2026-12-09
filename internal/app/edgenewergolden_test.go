package app

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// A SHOW SAYS ITS REPOSITORY'S NEWER GOLDEN FROM THE LEDGER ALONE (#1588): the newest when it
// is not the one the workspace was restored from, said as its own repository's golden for a
// workspace from the base, and nothing for one of the newest or one whose golden is unread.
func TestAShowSaysItsRepositorysNewerGolden(t *testing.T) {
	t.Parallel()

	ctl, a, _, _ := baseController(t)

	own := func() workspace.Golden {
		return publishedGolden(t, ctl, a, alloc.GoldenBuildRequest{Scope: "acme/web", RepositoryID: 7777,
			Image: "img@g1", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test"})
	}

	base := publishedGolden(t, ctl, a, alloc.GoldenBuildRequest{Kind: workspace.GoldenBase, Image: "img@g1", VCPU: 2,
		Memory: 4 * config.GiB, RequestedBy: "test"})
	first := own()

	e := &edgeWorkspaces{a: a, req: ctl.Requests}
	of := func(golden string) workspace.Workspace {
		return workspace.Workspace{GoldenID: golden, Repository: "acme/web", RepositoryID: 7777}
	}

	if n := e.NewerGolden(t.Context(), of(first.ID)); n != nil {
		t.Fatalf("a workspace of the newest golden was told of %+v", n)
	}

	second := own()

	n := e.NewerGolden(t.Context(), of(first.ID))
	if n == nil || n.ID != second.ID || n.PublishedAt == "" || n.ReplacesBase {
		t.Fatalf("a workspace of an older golden was told of %+v, want %s", n, second.ID)
	}

	if n := e.NewerGolden(t.Context(), of(base.ID)); n == nil || n.ID != second.ID || !n.ReplacesBase {
		t.Fatalf("a workspace of the base was told of %+v, want %s replacing the base", n, second.ID)
	}

	if n := e.NewerGolden(t.Context(), of(strings.Repeat("f", 32))); n != nil {
		t.Fatalf("a workspace whose golden is unread was told of %+v", n)
	}
}
