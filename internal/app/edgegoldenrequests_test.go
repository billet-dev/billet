package app

import (
	"context"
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

	g := publishedGolden(t, ctl, a, alloc.GoldenBuildRequest{Scope: "acme/web", RepositoryID: 7777, Image: "img@g1",
		VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test"})

	if st, err := a.SettleGoldenRequest(t.Context(), built.ID); err != nil || st != workspace.GoldenRequestBuilt {
		t.Fatalf("settling against golden %s = %q, %v", g.ID, st, err)
	}

	if got := e.RepositoryGoldenRequest(t.Context(), ws); got == nil || got.State != "built" || got.Requestable {
		t.Fatalf("with one built, a show says %+v, want it and not requestable", got)
	}

	// ITS GOLDEN RETIRED, the repository may ask again.
	if err := a.RetireGolden(t.Context(), g.ID); err != nil {
		t.Fatal(err)
	}

	if got := e.RepositoryGoldenRequest(t.Context(), ws); got == nil || got.State != "built" || !got.Requestable {
		t.Fatalf("with its golden retired, a show says %+v, want it requestable", got)
	}
}

// EVERY READ AND WITHDRAWAL OF A REQUEST IS ITS REQUESTER'S ALONE, through the edge's own methods on
// a real ledger: another person's request is not found, read or withdrawn, a person's list holds
// theirs alone, and a sign-in naming another than GitHub proved asks nothing.
func TestARequestIsItsRequestersAloneAtTheEdge(t *testing.T) {
	t.Parallel()

	ctl, a, _, _ := baseController(t)
	e := &edgeWorkspaces{a: a, req: ctl.Requests}
	octocat := api.WorkspaceOwner{Login: "octocat", ID: provedOctocat.User}

	mine, pending, err := e.RequestGolden(t.Context(), octocat, "acme/test", "ours")
	if err != nil || pending || mine.RequestedByID != provedOctocat.User {
		t.Fatalf("RequestGolden = %+v, %v, %v", mine, pending, err)
	}

	theirs, _, err := a.RecordGoldenRequest(t.Context(), workspace.GoldenRequest{RepositoryID: 8888,
		Scope: "acme/other", RequestedByID: 2002, RequestedBy: "hubot"})
	if err != nil {
		t.Fatal(err)
	}

	refusedAs := func(err error) int {
		r, ok := errors.AsType[*api.Refusal](err)
		if !ok {
			return 0
		}

		return r.Status
	}

	if _, err := e.GoldenRequestOf(t.Context(), theirs.ID, octocat.ID); refusedAs(err) != http.StatusNotFound {
		t.Fatalf("reading another's request = %v, want 404", err)
	}

	if err := e.CancelGoldenRequest(t.Context(), theirs.ID, octocat.ID); refusedAs(err) != http.StatusNotFound {
		t.Fatalf("withdrawing another's request = %v, want 404", err)
	}

	if got, err := a.GoldenRequest(t.Context(), theirs.ID); err != nil || got.State != workspace.GoldenRequestRequested {
		t.Fatalf("another's request is %s after a refused withdrawal", got.State)
	}

	list, err := e.GoldenRequestsOf(t.Context(), octocat.ID, 10)
	if err != nil || len(list) != 1 || list[0].ID != mine.ID {
		t.Fatalf("octocat's list is %+v, %v; want theirs alone", list, err)
	}

	impostor := api.WorkspaceOwner{Login: "octocat", ID: provedOctocat.User + 1}
	if _, _, err := e.RequestGolden(t.Context(), impostor, "acme/test", ""); refusedAs(err) != http.StatusForbidden {
		t.Fatalf("a sign-in naming another = %v, want 403", err)
	}
}

// A SHOW SAYS NOTHING OF A REQUEST IT COULD NOT READ, never that one may be asked.
func TestAShowSaysNothingOfARequestItCouldNotRead(t *testing.T) {
	t.Parallel()

	ctl, a, _, _ := baseController(t)
	e := &edgeWorkspaces{a: a, req: ctl.Requests}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if got := e.RepositoryGoldenRequest(ctx, workspace.Workspace{RepositoryID: 7777}); got != nil {
		t.Fatalf("a read that failed says %+v, want nothing", got)
	}

	if got := e.RepositoryGoldenRequest(t.Context(), workspace.Workspace{}); got != nil {
		t.Fatalf("a workspace with no repository id says %+v, want nothing", got)
	}
}

// THE EDGE READS A FAILED BUILD'S OUTPUT THROUGH GITHUB'S PROOF: the requester's read asks GitHub,
// by the request's ids, once each time, and a refusal reads nothing.
func TestTheEdgeReadsABuildsOutputThroughGitHubsProof(t *testing.T) {
	t.Parallel()

	ctl, a, _, access := baseController(t)
	e := &edgeWorkspaces{a: a, req: ctl.Requests}

	r, _, err := a.RecordGoldenRequest(t.Context(), workspace.GoldenRequest{RepositoryID: 7777, Scope: "acme/web",
		OrganisationID: 4242, RequestedByID: 1001, RequestedBy: "octocat"})
	if err != nil {
		t.Fatal(err)
	}

	g, err := a.ApproveGoldenRequest(t.Context(), r.ID, alloc.GoldenBuildRequest{Scope: "acme/web",
		RepositoryID: 7777, Image: "img@g1", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test"}, "ops")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.FailGoldenWithOutput(t.Context(), g.ID, workspace.GoldenBuilding, "its guest refused at its hold: build",
		"npm ERR! missing script\n"); err != nil {
		t.Fatal(err)
	}

	r, err = a.GoldenRequest(t.Context(), r.ID)
	if err != nil {
		t.Fatal(err)
	}

	owner := api.WorkspaceOwner{ID: 1001, Login: "octocat"}

	output, err := e.GoldenBuildOutput(t.Context(), owner, r)
	proofs, repository, proved := access.proved()

	if err != nil || output != "npm ERR! missing script\n" || proofs != 1 || repository != "acme/web" ||
		proved != (alloc.ProvedOwner{User: 1001, Organisation: 4242, Repository: 7777}) {
		t.Fatalf("the requester's read = %q, %v, GitHub asked %d times of %s as %+v; want the output, proved once by ids",
			output, err, proofs, repository, proved)
	}

	access.mu.Lock()
	access.err = errors.New("404 Not Found")
	access.mu.Unlock()

	if output, err := e.GoldenBuildOutput(t.Context(), owner, r); err == nil || output != "" {
		t.Fatalf("a read GitHub refused = %q, %v, want nothing", output, err)
	}

	if proofs, _, _ := access.proved(); proofs != 2 {
		t.Fatalf("GitHub was asked %d times, want once more", proofs)
	}
}
