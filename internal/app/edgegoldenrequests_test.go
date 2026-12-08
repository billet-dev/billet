package app

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// A REQUEST'S REFUSALS ARE ANSWERED IN THE API'S WORDS (#1588): another's or no such request not
// found, a repository with a golden a conflict, past the day's bound too many requests.
func TestARequestsRefusalsAreAnsweredInTheAPIsWords(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		err    error
		status int
	}{
		"not found":   {fmt.Errorf("%w: x", alloc.ErrGoldenRequestNotFound), http.StatusNotFound},
		"has golden":  {fmt.Errorf("%w: acme/web has golden g", alloc.ErrHasGolden), http.StatusConflict},
		"bounded":     {fmt.Errorf("%w: ada asked 10", alloc.ErrGoldenRequestsBounded), http.StatusTooManyRequests},
		"not decided": {fmt.Errorf("%w: golden request x is building", alloc.ErrWorkspaceRefused), http.StatusConflict},
	} {
		r, ok := errors.AsType[*api.Refusal](goldenRequestRefusal(tc.err, "acme/web"))
		if !ok || r.Status != tc.status {
			t.Errorf("%s: answered %+v, want %d", name, r, tc.status)
		}
	}

	if goldenRequestRefusal(nil, "acme/web") != nil {
		t.Error("no error was answered as a refusal")
	}
}

// A SHOW SAYS ITS REPOSITORY'S REQUEST FROM THE LEDGER, or that one may be asked, never who asked.
func TestAShowSaysItsRepositorysRequest(t *testing.T) {
	t.Parallel()

	ctl, a, _, _ := baseController(t)
	e := &edgeWorkspaces{a: a, req: ctl.Requests}
	ws := workspace.Workspace{Repository: "acme/web", RepositoryID: 7777}

	if got := e.RepositoryGoldenRequest(t.Context(), ws); got == nil || !got.Requestable || got.ID != "" {
		t.Fatalf("with no request, a show says %+v, want requestable", got)
	}

	r, _, err := a.RecordGoldenRequest(t.Context(), workspace.GoldenRequest{RepositoryID: 7777, Scope: "acme/web",
		RequestedByID: 1001, RequestedBy: "octocat"})
	if err != nil {
		t.Fatal(err)
	}

	got := e.RepositoryGoldenRequest(t.Context(), ws)
	if got == nil || got.ID != r.ID || got.State != "requested" || got.Requestable || got.RequestedAt == "" {
		t.Fatalf("with one open, a show says %+v", got)
	}

	if err := a.CancelGoldenRequest(t.Context(), r.ID, 1001); err != nil {
		t.Fatal(err)
	}

	if got := e.RepositoryGoldenRequest(t.Context(), ws); got == nil || got.State != "cancelled" || !got.Requestable {
		t.Fatalf("with one withdrawn, a show says %+v, want it and requestable", got)
	}

	// A BUILT ONE IS NOT ASKED AGAIN: its golden is the repository's.
	built, _, err := a.RecordGoldenRequest(t.Context(), workspace.GoldenRequest{RepositoryID: 7777,
		Scope: "acme/web", RequestedByID: 1001, RequestedBy: "octocat"})
	if err != nil {
		t.Fatal(err)
	}

	g := publishedGolden(t, ctl, a, alloc.GoldenBuildRequest{Scope: "acme/web", RepositoryID: 7777, Image: "img",
		VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test"})

	if st, err := a.SettleGoldenRequest(t.Context(), built.ID); err != nil || st != workspace.GoldenRequestBuilt {
		t.Fatalf("settling against golden %s = %q, %v", g.ID, st, err)
	}

	if got := e.RepositoryGoldenRequest(t.Context(), ws); got == nil || got.State != "built" || got.Requestable {
		t.Fatalf("with one built, a show says %+v, want it and not requestable", got)
	}
}
