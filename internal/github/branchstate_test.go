package github

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeHead is the commit the fake's branch points at.
const fakeHead = "0123456789abcdef0123456789abcdef01234567"

// branchFake is the workspaces fake with a repository's branches and pull requests.
func branchFake(t *testing.T, branchStatus int, pulls []map[string]any) (WorkspaceTokens, *[]string) {
	t.Helper()

	return branchFakeAnswering(t, branchStatus, "", pulls)
}

// branchFakeAnswering is branchFake whose branch answer is raw where it is not empty.
func branchFakeAnswering(t *testing.T, branchStatus int, raw string, pulls []map[string]any,
) (WorkspaceTokens, *[]string) {
	t.Helper()

	w, asked, _ := branchFakeFull(t, branchStatus, raw, pulls)

	return w, asked
}

// branchFakeFull is branchFakeAnswering with its workspaces fake, whose mint answers a token
// that may read the repository's contents and pull requests, and whose branch and pull
// requests answer only that token.
func branchFakeFull(t *testing.T, branchStatus int, raw string, pulls []map[string]any,
) (WorkspaceTokens, *[]string, *workspacesFake) {
	t.Helper()

	f := newWorkspacesFake(t)
	f.repo["default_branch"] = "main"
	f.minted = func(repoID int64) map[string]any {
		return map[string]any{
			"token": mintedTok, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"permissions":          map[string]any{"contents": "read", "pull_requests": "read", "metadata": "read"},
			"repository_selection": "selected",
			"repositories":         []any{map[string]any{"id": repoID, "full_name": "acme/widgets"}},
		}
	}

	var asked []string

	// ONLY THE TOKEN MINTED FOR THE READ: the installation's own may not read a branch.
	minted := func(r *http.Request) bool {
		if got := r.Header.Get("Authorization"); got != "Bearer "+mintedTok {
			t.Errorf("%s was read with %q, want the token minted for the read", r.URL.Path, got)

			return false
		}

		return true
	}

	mux := http.NewServeMux()
	mux.Handle("/", f.handler())
	mux.HandleFunc("GET /repositories/{id}/branches/{branch...}", func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, "branch "+r.PathValue("branch"))

		if !minted(r) {
			w.WriteHeader(http.StatusForbidden)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(branchStatus)

		body := `{"name":"` + r.PathValue("branch") + `","commit":{"sha":"` + fakeHead + `"}}`
		if raw != "" {
			body = raw
		}

		if _, err := w.Write([]byte(body)); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("GET /repositories/{id}/pulls", func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, "pulls "+r.URL.Query().Get("head")+" "+r.URL.Query().Get("state"))

		if !minted(r) {
			w.WriteHeader(http.StatusForbidden)

			return
		}

		w.Header().Set("Content-Type", "application/json")

		if err := json.NewEncoder(w).Encode(pulls); err != nil {
			t.Error(err)
		}
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return NewWorkspaceTokensAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey()), &asked, f
}

func pull(number int, repoID int64, url string) map[string]any {
	return map[string]any{"number": number, "html_url": url, "state": "open",
		"head": map[string]any{"ref": "billet/fix", "repo": map[string]any{"id": repoID}}}
}

// A BRANCH'S STATE IS GITHUB'S WORD (#1321): pushed or not, and the newest pull request whose
// head is that branch of that very repository, by its id, its link the repository's own; a
// fork's pull request of the same branch name, or a link elsewhere, is no run's.
func TestABranchsStateIsGitHubsWord(t *testing.T) {
	t.Parallel()

	own := "https://github.com/acme/widgets/pull/"

	// A PULL REQUEST FROM A FORK SINCE DELETED, whose head GitHub names no repository of; one
	// of another branch; and one numbered nothing: none is the run's.
	deleted := pull(12, fakeRepoID, own+"12")
	deleted["head"] = map[string]any{"ref": "billet/fix", "repo": nil}

	other := pull(11, fakeRepoID, own+"11")
	other["head"] = map[string]any{"ref": "billet/other", "repo": map[string]any{"id": fakeRepoID}}

	w, asked, f := branchFakeFull(t, http.StatusOK, "", []map[string]any{
		deleted,
		other,
		pull(0, fakeRepoID, own+"0"),
		pull(9, 99, own+"9"),
		pull(8, fakeRepoID, "https://evil.example/acme/widgets/pull/8"),
		pull(7, fakeRepoID, own+"7"),
		pull(6, fakeRepoID, own+"6"),
	})

	got, err := w.BranchState(t.Context(), "acme/widgets", fakeRepoID, "billet/fix")
	if err != nil {
		t.Fatalf("BranchState: %v", err)
	}

	// READ WITH A TOKEN OF ITS OWN, for that one repository, that may only read its contents and
	// its pull requests, revoked after (measured 2026-12-06: the installation's is refused).
	f.mu.Lock()
	mintAsked, revoked := f.asked, slicesClone(f.revokedBearers)
	f.mu.Unlock()

	if perms, err := json.Marshal(mintAsked["permissions"]); err != nil ||
		string(perms) != `{"contents":"read","pull_requests":"read"}` || len(revoked) != 1 || revoked[0] != mintedTok {
		t.Errorf("the read minted %s (%v) and revoked %q, want contents and pull requests read, revoked once", perms,
			err, revoked)
	}

	if !got.Pushed || got.Head != fakeHead || got.PRNumber != 7 || got.PRURL != own+"7" || !got.PROpen ||
		got.DefaultBranch != "main" {
		t.Errorf("the branch's state is %+v, want pushed at its commit with pull request 7 open, the newest of "+
			"its own", got)
	}

	// A NEWER CLOSED ONE NEVER HIDES AN OPEN ONE; WITH NONE OPEN, THE NEWEST, merged or not, is
	// named and said not open.
	closed := pull(7, fakeRepoID, own+"7")
	closed["state"] = "closed"

	w, _ = branchFake(t, http.StatusOK, []map[string]any{closed, pull(6, fakeRepoID, own+"6")})
	if got, err := w.BranchState(t.Context(), "acme/widgets", fakeRepoID, "billet/fix"); err != nil ||
		got.PRNumber != 6 || !got.PROpen {
		t.Errorf("a branch whose newest pull request is closed and an older open reads %+v (%v), want 6, open", got,
			err)
	}

	older := pull(5, fakeRepoID, own+"5")
	older["state"] = "closed"

	w, _ = branchFake(t, http.StatusOK, []map[string]any{closed, older})
	if got, err := w.BranchState(t.Context(), "acme/widgets", fakeRepoID, "billet/fix"); err != nil ||
		got.PRNumber != 7 || got.PROpen {
		t.Errorf("a branch whose pull requests are all closed reads %+v (%v), want the newest, 7, not open", got, err)
	}

	if len(*asked) != 2 || (*asked)[0] != "branch billet/fix" || (*asked)[1] != "pulls acme:billet/fix all" {
		t.Errorf("GitHub was asked %q", *asked)
	}

	w, _ = branchFake(t, http.StatusNotFound, nil)
	if got, err := w.BranchState(t.Context(), "acme/widgets", fakeRepoID, "billet/fix"); err != nil || got.Pushed ||
		got.PRNumber != 0 {
		t.Errorf("a branch GitHub does not hold reads %+v (%v), want not pushed", got, err)
	}

	w, _ = branchFake(t, http.StatusBadGateway, nil)
	if got, err := w.BranchState(t.Context(), "acme/widgets", fakeRepoID, "billet/fix"); err == nil ||
		got != (BranchState{}) {
		t.Errorf("a branch GitHub did not answer reads %+v (%v), want could-not-tell", got, err)
	}

	// ANOTHER REPOSITORY'S ID IS NOT THIS ONE: the repository's own read refuses it before any
	// branch is asked.
	w, asked = branchFake(t, http.StatusOK, nil)
	if _, err := w.BranchState(t.Context(), "acme/widgets", fakeRepoID+1, "billet/fix"); err == nil ||
		len(*asked) != 0 {
		t.Errorf("a branch of an id that is not the repository's answered %v after asking %q", err, *asked)
	}
}

// A BRANCH'S ANSWER NAMES THE BRANCH ASKED AND ITS COMMIT, or it is no answer: another
// branch, no commit, or a commit that is no object name is could-not-tell.
func TestABranchsAnswerNamesItsCommit(t *testing.T) {
	t.Parallel()

	for name, raw := range map[string]string{
		"another branch":   `{"name":"billet/other","commit":{"sha":"` + fakeHead + `"}}`,
		"no commit":        `{"name":"billet/fix"}`,
		"a short commit":   `{"name":"billet/fix","commit":{"sha":"0123456"}}`,
		"capitals":         `{"name":"billet/fix","commit":{"sha":"0123456789ABCDEF0123456789abcdef01234567"}}`,
		"not a document":   `[]`,
		"a commit of junk": `{"name":"billet/fix","commit":{"sha":"0123456789abcdef0123456789abcdef0123456g"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w, _ := branchFakeAnswering(t, http.StatusOK, raw, nil)
			if got, err := w.BranchState(t.Context(), "acme/widgets", fakeRepoID, "billet/fix"); err == nil ||
				got != (BranchState{}) {
				t.Errorf("a branch answered %s reads %+v (%v), want could-not-tell", raw, got, err)
			}
		})
	}

	// A REPOSITORY OF SHA-256 OBJECTS names its commits in 64 digits.
	long := strings.Repeat("ab", 32)

	w, _ := branchFakeAnswering(t, http.StatusOK, `{"name":"billet/fix","commit":{"sha":"`+long+`"}}`, nil)
	if got, err := w.BranchState(t.Context(), "acme/widgets", fakeRepoID, "billet/fix"); err != nil ||
		got.Head != long {
		t.Errorf("a branch at a SHA-256 commit reads %+v (%v)", got, err)
	}
}

// A READ THAT FAILED STILL REVOKES ITS TOKEN, and an answer that carries the token is not read:
// GitHub's 502 for the branch, and a branch answer echoing the minted token, are each an error,
// the token ended either way.
func TestABranchReadThatFailedStillRevokesItsToken(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		status int
		raw    string
	}{
		"GitHub's 502": {status: http.StatusBadGateway, raw: `{"message":"Server Error"}`},
		// THE TOKEN BESIDE AN ANSWER THAT OTHERWISE READS: only the check for it refuses it.
		"an answer with the token": {status: http.StatusOK, raw: `{"name":"billet/fix","commit":{"sha":"` + fakeHead +
			`"},"_links":{"self":"` + mintedTok + `"}}`},
	} {
		w, _, f := branchFakeFull(t, tc.status, tc.raw, nil)

		if got, err := w.BranchState(t.Context(), "acme/widgets", fakeRepoID, "billet/fix"); err == nil ||
			strings.Contains(err.Error(), mintedTok) || got != (BranchState{}) {
			t.Errorf("%s: BranchState = %+v, %v; want an error that quotes nothing", name, got, err)
		}

		f.mu.Lock()
		revoked := slicesClone(f.revokedBearers)
		f.mu.Unlock()

		if len(revoked) != 1 || revoked[0] != mintedTok {
			t.Errorf("%s: the read's token was revoked %q, want once", name, revoked)
		}
	}
}
