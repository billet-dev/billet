package github

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// openedPull is GitHub's 201 for pull request 31 of acme/widgets from billet/fix into base.
func openedPull(base string) map[string]any {
	return map[string]any{"number": 31, "state": "open",
		"html_url": "https://github.com/acme/widgets/pull/31",
		"head":     map[string]any{"ref": "billet/fix", "repo": map[string]any{"id": fakeRepoID}},
		"base":     map[string]any{"ref": base}}
}

// pullsServer answers one POST of a pull request with status and answer, recording what it was
// sent and by which bearer.
type pullsServer struct {
	mu     sync.Mutex
	path   string
	bearer string
	sent   map[string]any
	count  int
}

func (s *pullsServer) handler(t *testing.T, status int, answer func() []byte) http.HandlerFunc {
	t.Helper()

	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}

		var sent map[string]any
		if err := json.Unmarshal(raw, &sent); err != nil {
			t.Errorf("a pull request's open sent %q, not JSON: %v", raw, err)
		}

		s.mu.Lock()
		s.path, s.bearer, s.sent = r.Method+" "+r.URL.Path, strings.TrimPrefix(r.Header.Get("Authorization"),
			"Bearer "), sent
		s.count++
		s.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)

		if _, err := w.Write(answer()); err != nil {
			t.Error(err)
		}
	}
}

func asJSON(t *testing.T, v any) func() []byte {
	t.Helper()

	return func() []byte {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Error(err)
		}

		return raw
	}
}

var fixAsk = PullRequestAsk{Repository: "acme/widgets", RepositoryID: fakeRepoID, Head: "billet/fix", Base: "main",
	Title: "nightly: billet/fix", Body: "billet opened this pull request."}

// A PULL REQUEST'S OPEN IS ONE POST WITH THE TOKEN IT IS GIVEN, AND ITS ANSWER IS HELD TO WHAT
// WAS ASKED (#1321): a 201 naming that head and base on the repository's own pull path is
// opened; one naming anything else, or carrying the token, is could-not-tell; GitHub's 422 for
// an open pull request of the head, or a head with nothing to merge, is said as such; anything
// else is GitHub's error.
func TestAPullRequestsOpenIsHeldToWhatWasAsked(t *testing.T) {
	t.Parallel()

	tok := NewRepositoryToken("ghs_pulls", time.Now().Add(time.Hour), fakeRepoID, "acme/widgets")

	wrong := func(change func(map[string]any)) func() []byte {
		pr := openedPull("main")
		change(pr)

		return asJSON(t, pr)
	}

	for name, tc := range []struct {
		status  int
		answer  func() []byte
		want    error
		opened  bool
		unknown bool
	}{
		{status: http.StatusCreated, answer: asJSON(t, openedPull("main")), opened: true},
		{status: http.StatusCreated, answer: wrong(func(p map[string]any) { p["state"] = "closed" }), unknown: true},
		{status: http.StatusCreated, answer: wrong(func(p map[string]any) {
			p["html_url"] = "https://evil.example/acme/widgets/pull/31"
		}), unknown: true},
		{status: http.StatusCreated, answer: wrong(func(p map[string]any) { p["number"] = 0 }), unknown: true},
		{status: http.StatusCreated, answer: wrong(func(p map[string]any) {
			p["head"] = map[string]any{"ref": "billet/other", "repo": map[string]any{"id": fakeRepoID}}
		}), unknown: true},
		{status: http.StatusCreated, answer: wrong(func(p map[string]any) {
			p["head"] = map[string]any{"ref": "billet/fix", "repo": map[string]any{"id": 99}}
		}), unknown: true},
		{status: http.StatusCreated, answer: wrong(func(p map[string]any) { p["base"] = map[string]any{"ref": "dev"} }),
			unknown: true},
		// A MEMBER NAMED TWICE, ITS LAST VALUE A VALID ONE; THE TOKEN IN AN OTHERWISE VALID 201.
		{status: http.StatusCreated, answer: wrong(func(p map[string]any) { p["number"] = 0 }), unknown: true},
		{status: http.StatusCreated, answer: func() []byte {
			raw := asJSON(t, openedPull("main"))()

			return append([]byte(`{"state":"closed",`), raw[1:]...)
		}, unknown: true},
		{status: http.StatusCreated, answer: wrong(func(p map[string]any) { p["title"] = "ghs_pulls" }), unknown: true},
		{status: http.StatusUnprocessableEntity, answer: asJSON(t, map[string]any{"message": "ghs_pulls",
			"errors": []any{map[string]any{"message": "A pull request already exists for acme:billet/fix."}}}),
			unknown: true},
		{status: http.StatusCreated, answer: wrong(func(p map[string]any) {
			p["head"] = map[string]any{"ref": "billet/fix", "repo": nil}
		}), unknown: true},
		{status: http.StatusUnprocessableEntity, answer: asJSON(t, map[string]any{"message": "Validation Failed",
			"errors": []any{map[string]any{"resource": "PullRequest", "code": "custom",
				"message": "A pull request already exists for acme:billet/fix."}}}), want: ErrPullRequestExists},
		{status: http.StatusUnprocessableEntity, answer: asJSON(t, map[string]any{"message": "Validation Failed",
			"errors": []any{map[string]any{"resource": "PullRequest", "code": "custom",
				"message": "No commits between main and billet/fix"}}}), want: ErrNoCommitsBetween},
		{status: http.StatusUnprocessableEntity, answer: asJSON(t, map[string]any{"message": "Validation Failed",
			"errors": []any{map[string]any{"message": "something else"}}})},
		{status: http.StatusForbidden, answer: asJSON(t, map[string]any{"message": "Resource not accessible"})},
	} {
		t.Run(strconv.Itoa(name), func(t *testing.T) {
			t.Parallel()

			var s pullsServer

			srv := httptest.NewServer(s.handler(t, tc.status, tc.answer))
			t.Cleanup(srv.Close)

			got, err := OpenPullRequestWith(t.Context(), srv.Client(), srv.URL, tok, fixAsk)

			switch {
			case tc.opened && (err != nil || got.Number != 31 || got.Base != "main" ||
				got.URL != "https://github.com/acme/widgets/pull/31"):
				t.Errorf("the open answered %+v, %v; want pull request 31", got, err)
			case tc.want != nil && !errors.Is(err, tc.want):
				t.Errorf("the open answered %v, want %v", err, tc.want)
			case tc.unknown && !errors.Is(err, errNoAnswer):
				t.Errorf("the open answered %+v, %v; want could-not-tell", got, err)
			case !tc.opened && tc.want == nil && !tc.unknown && (err == nil || errors.Is(err, ErrPullRequestExists) ||
				errors.Is(err, ErrNoCommitsBetween) || errors.Is(err, errNoAnswer)):
				t.Errorf("the open answered %v, want GitHub's own error", err)
			}

			if !tc.opened && got != (OpenedPullRequest{}) {
				t.Errorf("a refused open answered %+v", got)
			}

			if err != nil && strings.Contains(err.Error(), "ghs_pulls") {
				t.Errorf("the refusal quoted the token: %v", err)
			}

			// ONE POST, TO THE REPOSITORY BY ITS ID, WITH THE TOKEN AND NOTHING BUT WHAT WAS ASKED.
			s.mu.Lock()
			defer s.mu.Unlock()

			if s.count != 1 || s.path != "POST /repositories/"+strconv.Itoa(fakeRepoID)+"/pulls" ||
				s.bearer != "ghs_pulls" {
				t.Errorf("GitHub was sent %d requests, the last %s with %q", s.count, s.path, s.bearer)
			}

			want := map[string]any{"title": fixAsk.Title, "head": "billet/fix", "base": "main", "body": fixAsk.Body,
				"maintainer_can_modify": false}

			if got, err := json.Marshal(s.sent); err != nil || !bytes.Equal(got, asJSON(t, want)()) {
				t.Errorf("the open sent %s, want %s", got, asJSON(t, want)())
			}
		})
	}
}

// openFake is the workspaces fake that also holds the repository's branches, read only with the
// token minted for the open, and takes a pull request's open, its mint answering pull_requests
// write and contents read.
func openFake(t *testing.T, status int, answer func() []byte) (*workspacesFake, *pullsServer, WorkspaceTokens) {
	t.Helper()

	f := newWorkspacesFake(t)
	f.repo["default_branch"] = "main"
	f.minted = func(repoID int64) map[string]any {
		return map[string]any{
			"token": mintedTok, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"permissions":          map[string]any{"pull_requests": "write", "contents": "read", "metadata": "read"},
			"repository_selection": "selected",
			"repositories":         []any{map[string]any{"id": repoID, "full_name": "acme/widgets"}},
		}
	}

	var s pullsServer

	mux := http.NewServeMux()
	mux.Handle("/", f.handler())
	mux.HandleFunc("GET /repositories/{id}/branches/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		// THE BASE, READ WITH THE OPEN'S TOKEN: the installation's own may not read a branch.
		if got := r.Header.Get("Authorization"); got != "Bearer "+mintedTok {
			t.Errorf("the base was read with %q, want the token minted for the open", got)
			w.WriteHeader(http.StatusForbidden)

			return
		}

		if r.PathValue("branch") != "release" {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		w.Header().Set("Content-Type", "application/json")

		if _, err := w.Write([]byte(`{"name":"release","commit":{"sha":"` + fakeHead + `"}}`)); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("POST /repositories/{id}/pulls", s.handler(t, status, answer))

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return f, &s, NewWorkspaceTokensAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey())
}

// BILLET OPENS A RUN'S PULL REQUEST AS ITS OWNER'S, PROVED AGAIN, WITH A TOKEN THAT MAY ONLY
// WRITE PULL REQUESTS, REVOKED AFTER (#1321): into the schedule's ref where GitHub says it is a
// branch, else the default branch, and never from either.
func TestBilletOpensARunsPullRequestWithATokenOfItsOwn(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		base     string
		wantBase string
	}{
		"a branch of the repository": {base: "release", wantBase: "release"},
		"no base named":              {wantBase: "main"},
		"a ref that is no branch":    {base: "v1.2.0", wantBase: "main"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, s, w := openFake(t, http.StatusCreated, asJSON(t, openedPull(tc.wantBase)))

			ask := fixAsk
			ask.Base = tc.base

			got, err := w.OpenPullRequest(t.Context(), adaOnWidgets, ask)
			if err != nil || got.Number != 31 || got.Base != tc.wantBase {
				t.Fatalf("OpenPullRequest = %+v, %v; want 31 into %s", got, err, tc.wantBase)
			}

			s.mu.Lock()
			bearer, base := s.bearer, s.sent["base"]
			s.mu.Unlock()

			if bearer != mintedTok || base != tc.wantBase {
				t.Errorf("the open was sent with %q into %v, want the minted token into %s", bearer, base,
					tc.wantBase)
			}

			f.mu.Lock()
			asked, revoked := f.asked, slicesClone(f.revokedBearers)
			f.mu.Unlock()

			if got, err := json.Marshal(asked["permissions"]); err != nil ||
				string(got) != `{"contents":"read","pull_requests":"write"}` {
				t.Errorf("the token was minted with %s (%v), want pull_requests write and contents read", got, err)
			}

			if len(revoked) != 1 || revoked[0] != mintedTok {
				t.Errorf("the token was revoked %q, want once", revoked)
			}
		})
	}
}

func slicesClone(s []string) []string { return append([]string(nil), s...) }

// NOTHING IS MINTED OR OPENED FOR A PULL REQUEST BILLET MAY NOT OPEN: from the base or the
// default branch, on another repository than the proof's, or for an owner GitHub no longer
// lets write it.
func TestNothingIsMintedForAPullRequestBilletMayNotOpen(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(f *workspacesFake, ask *PullRequestAsk, req *WorkspaceRequest)
		want   error
	}{
		"from the default branch": {change: func(_ *workspacesFake, ask *PullRequestAsk, _ *WorkspaceRequest) {
			ask.Head = "main"
		}, want: ErrHeadIsBase},
		"from its base": {change: func(_ *workspacesFake, ask *PullRequestAsk, _ *WorkspaceRequest) {
			ask.Head, ask.Base = "release", "release"
		}, want: ErrHeadIsBase},
		"from the default branch into another": {change: func(_ *workspacesFake, ask *PullRequestAsk,
			_ *WorkspaceRequest,
		) {
			ask.Head, ask.Base = "main", "release"
		}, want: ErrHeadIsBase},
		"no head": {change: func(_ *workspacesFake, ask *PullRequestAsk, _ *WorkspaceRequest) {
			ask.Head = ""
		}, want: ErrHeadIsBase},
		"another repository than the proof's": {change: func(_ *workspacesFake, ask *PullRequestAsk,
			_ *WorkspaceRequest,
		) {
			ask.RepositoryID++
		}},
		"an owner who may no longer write": {change: func(f *workspacesFake, _ *PullRequestAsk, _ *WorkspaceRequest) {
			f.deny("read")
		}, want: ErrNoWriteAccess},
		"a repository with no default branch named": {change: func(f *workspacesFake, _ *PullRequestAsk,
			_ *WorkspaceRequest,
		) {
			delete(f.repo, "default_branch")
		}, want: errNoAnswer},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, s, w := openFake(t, http.StatusCreated, asJSON(t, openedPull("main")))

			ask, req := fixAsk, adaOnWidgets
			tc.change(f, &ask, &req)

			got, err := w.OpenPullRequest(t.Context(), req, ask)
			if err == nil || got != (OpenedPullRequest{}) || tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("OpenPullRequest = %+v, %v; want refused with %v", got, err, tc.want)
			}

			s.mu.Lock()
			opened := s.count
			s.mu.Unlock()

			if mints := f.workspaceMints.Load(); mints != 0 || opened != 0 {
				t.Errorf("a refused pull request minted %d tokens and was sent %d times", mints, opened)
			}
		})
	}
}

// A REFUSED OPEN STILL REVOKES ITS TOKEN: GitHub's 422 for a head with nothing to merge is said,
// and the token minted for it ended.
func TestARefusedOpenStillRevokesItsToken(t *testing.T) {
	t.Parallel()

	f, _, w := openFake(t, http.StatusUnprocessableEntity, asJSON(t, map[string]any{"message": "Validation Failed",
		"errors": []any{map[string]any{"message": "No commits between main and billet/fix"}}}))

	if _, err := w.OpenPullRequest(t.Context(), adaOnWidgets, fixAsk); !errors.Is(err, ErrNoCommitsBetween) {
		t.Fatalf("OpenPullRequest = %v, want ErrNoCommitsBetween", err)
	}

	f.mu.Lock()
	revoked := slicesClone(f.revokedBearers)
	f.mu.Unlock()

	if len(revoked) != 1 || revoked[0] != mintedTok {
		t.Errorf("a refused open's token was revoked %q, want once", revoked)
	}
}

// A BASE GITHUB COULD NOT SAY IS A BRANCH IS COULD-NOT-TELL, never the default branch: nothing is
// opened, and the token minted to read it is revoked.
func TestABaseGitHubCouldNotReadOpensNothing(t *testing.T) {
	t.Parallel()

	f := newWorkspacesFake(t)
	f.repo["default_branch"] = "main"
	f.minted = func(repoID int64) map[string]any {
		return map[string]any{
			"token": mintedTok, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"permissions":          map[string]any{"pull_requests": "write", "contents": "read", "metadata": "read"},
			"repository_selection": "selected",
			"repositories":         []any{map[string]any{"id": repoID, "full_name": "acme/widgets"}},
		}
	}

	var s pullsServer

	mux := http.NewServeMux()
	mux.Handle("/", f.handler())
	mux.HandleFunc("GET /repositories/{id}/branches/{branch...}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	mux.HandleFunc("POST /repositories/{id}/pulls", s.handler(t, http.StatusCreated, asJSON(t, openedPull("release"))))

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	w := NewWorkspaceTokensAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey())

	ask := fixAsk
	ask.Base = "release"

	if got, err := w.OpenPullRequest(t.Context(), adaOnWidgets, ask); err == nil || got != (OpenedPullRequest{}) {
		t.Errorf("an open whose base GitHub could not read answered %+v, %v", got, err)
	}

	s.mu.Lock()
	opened := s.count
	s.mu.Unlock()

	f.mu.Lock()
	revoked := slicesClone(f.revokedBearers)
	f.mu.Unlock()

	if opened != 0 || len(revoked) != 1 || revoked[0] != mintedTok {
		t.Errorf("an open whose base GitHub could not read was sent %d times, its token revoked %q", opened, revoked)
	}
}
