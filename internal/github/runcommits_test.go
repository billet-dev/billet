package github

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// runStart is the commit the fake's runs start from.
const runStart = "1111111111111111111111111111111111111111"

// runFake is the workspaces fake whose commit and comparison answer only the token minted for the
// read: the commit's answer is commit (with commitStatus), and the comparison's compare (with
// compareStatus). asked records each path read.
func runFake(t *testing.T, commitStatus int, commit string, compareStatus int, compare string,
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

	answer := func(w http.ResponseWriter, r *http.Request, status int, body, accept string) {
		asked = append(asked, r.URL.Path+"?"+r.URL.RawQuery)

		if got := r.Header.Get("Authorization"); got != "Bearer "+mintedTok {
			t.Errorf("%s was read with %q, want the token minted for the read", r.URL.Path, got)
			w.WriteHeader(http.StatusForbidden)

			return
		}

		if accept != "" && r.Header.Get("Accept") != accept {
			t.Errorf("%s was asked for %q, want %q", r.URL.Path, r.Header.Get("Accept"), accept)
		}

		w.WriteHeader(status)

		if _, err := w.Write([]byte(body)); err != nil {
			t.Error(err)
		}
	}

	mux := http.NewServeMux()
	mux.Handle("/", f.handler())
	mux.HandleFunc("GET /repositories/{id}/commits/{ref...}", func(w http.ResponseWriter, r *http.Request) {
		answer(w, r, commitStatus, commit, "application/vnd.github.sha")
	})
	mux.HandleFunc("GET /repositories/{id}/compare/{spec...}", func(w http.ResponseWriter, r *http.Request) {
		answer(w, r, compareStatus, compare, "")
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return NewWorkspaceTokensAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey()), &asked, f
}

// A RUN'S START IS THE COMMIT ITS REF NAMES, GITHUB'S WORD (#1425): the default branch's head for no ref,
// a ref named in full by its path, a commit of either length; anything but one whole commit is an error,
// the token revoked either way.
func TestARunsStartIsTheCommitItsRefNames(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("ab", 32)

	for name, tc := range map[string]struct {
		ref, path, body string
	}{
		"the default branch":     {path: "/repositories/1428039985/commits/HEAD?", body: runStart},
		"a ref in full":          {ref: "refs/heads/release/1", path: "/repositories/1428039985/commits/refs/heads/release/1?", body: runStart},
		"a SHA-256 repository's": {ref: "main", path: "/repositories/1428039985/commits/main?", body: long},
	} {
		w, asked, f := runFake(t, http.StatusOK, tc.body, http.StatusOK, "")

		got, err := w.CommitOf(t.Context(), "acme/widgets", fakeRepoID, tc.ref)
		if err != nil || got != tc.body {
			t.Errorf("%s: CommitOf = %q, %v; want %q", name, got, err, tc.body)
		}

		if len(*asked) != 1 || (*asked)[0] != tc.path {
			t.Errorf("%s: GitHub was asked %q, want %q", name, *asked, tc.path)
		}

		f.mu.Lock()
		revoked := slicesClone(f.revokedBearers)
		f.mu.Unlock()

		if len(revoked) != 1 || revoked[0] != mintedTok {
			t.Errorf("%s: the read's token was revoked %q, want once", name, revoked)
		}
	}

	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"a short commit":    {http.StatusOK, "0123456"},
		"capitals":          {http.StatusOK, strings.ToUpper(fakeHead)},
		"a commit and more": {http.StatusOK, runStart + "\n"},
		"a document":        {http.StatusOK, `{"sha":"` + runStart + `"}`},
		"the token":         {http.StatusOK, `{"sha":"` + mintedTok + `"}`},
		"a ref not there":   {http.StatusUnprocessableEntity, `{"message":"No commit found for SHA: x"}`},
		"GitHub's 502":      {http.StatusBadGateway, `{"message":"Server Error"}`},
	} {
		w, _, f := runFake(t, tc.status, tc.body, http.StatusOK, "")

		if got, err := w.CommitOf(t.Context(), "acme/widgets", fakeRepoID, "main"); err == nil ||
			strings.Contains(err.Error(), mintedTok) || got != "" {
			t.Errorf("%s: CommitOf = %q, %v; want an error that quotes nothing", name, got, err)
		}

		f.mu.Lock()
		revoked := slicesClone(f.revokedBearers)
		f.mu.Unlock()

		if len(revoked) != 1 {
			t.Errorf("%s: the read's token was revoked %q, want once", name, revoked)
		}
	}
}

// A RUN'S BRANCH IS COMPARED WITH ITS START, GITHUB'S WORD (#1425): its status, every commit it adds with
// the emails git recorded and the accounts GitHub maps them to, and whether GitHub listed all it counted;
// anything but a whole comparison is an error.
func TestARunsBranchIsComparedWithItsStart(t *testing.T) {
	t.Parallel()

	commit := `{"sha":"` + fakeHead + `","author":{"id":583231},"committer":null,` +
		`"commit":{"author":{"email":"583231+octocat@users.noreply.github.com"},"committer":{"email":"c@example.com"}}}`

	w, asked, _ := runFake(t, http.StatusOK, "", http.StatusOK,
		`{"status":"ahead","total_commits":1,"commits":[`+commit+`]}`)

	got, err := w.RunCommitsOf(t.Context(), "acme/widgets", fakeRepoID, runStart, fakeHead)
	if err != nil || got.Status != "ahead" || !got.Listed || len(got.Commits) != 1 ||
		got.Commits[0] != (RunCommit{SHA: fakeHead, AuthorEmail: "583231+octocat@users.noreply.github.com",
			CommitterEmail: "c@example.com", AuthorID: 583231}) {
		t.Errorf("RunCommitsOf = %+v, %v", got, err)
	}

	if want := "/repositories/1428039985/compare/" + runStart + "..." + fakeHead + "?per_page=100"; len(*asked) != 1 ||
		(*asked)[0] != want {
		t.Errorf("GitHub was asked %q, want %q", *asked, want)
	}

	// MORE COUNTED THAN LISTED is a comparison that cannot say every commit.
	w, _, _ = runFake(t, http.StatusOK, "", http.StatusOK, `{"status":"ahead","total_commits":2,"commits":[`+commit+`]}`)
	if got, err := w.RunCommitsOf(t.Context(), "acme/widgets", fakeRepoID, runStart, fakeHead); err != nil ||
		got.Listed {
		t.Errorf("a comparison listing 1 of 2 reads %+v (%v), want not listed whole", got, err)
	}

	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"an unknown status":       {http.StatusOK, `{"status":"sideways","total_commits":0,"commits":[]}`},
		"no status":               {http.StatusOK, `{"total_commits":0,"commits":[]}`},
		"no count":                {http.StatusOK, `{"status":"identical","commits":[]}`},
		"no commits":              {http.StatusOK, `{"status":"identical","total_commits":0}`},
		"a null commit":           {http.StatusOK, `{"status":"ahead","total_commits":1,"commits":[null]}`},
		"a commit of junk":        {http.StatusOK, `{"status":"ahead","total_commits":1,"commits":[{"sha":"x","commit":{}}]}`},
		"a commit with no record": {http.StatusOK, `{"status":"ahead","total_commits":1,"commits":[{"sha":"` + fakeHead + `"}]}`},
		"a status twice":          {http.StatusOK, `{"status":"ahead","status":"identical","total_commits":0,"commits":[]}`},
		"the token":               {http.StatusOK, `{"status":"identical","total_commits":0,"commits":[],"x":"` + mintedTok + `"}`},
		"a branch not there":      {http.StatusNotFound, `{"message":"Not Found"}`},
	} {
		w, _, _ := runFake(t, http.StatusOK, "", tc.status, tc.body)

		if got, err := w.RunCommitsOf(t.Context(), "acme/widgets", fakeRepoID, runStart, fakeHead); err == nil ||
			strings.Contains(err.Error(), mintedTok) {
			t.Errorf("%s: RunCommitsOf = %+v, %v; want an error that quotes nothing", name, got, err)
		}
	}

	// TWO WHOLE COMMITS OR NOTHING IS ASKED: never a name GitHub would resolve again.
	for _, pair := range [][2]string{{"main", fakeHead}, {runStart, "billet/fix"}, {runStart, "heads/main"}} {
		w, asked, _ = runFake(t, http.StatusOK, "", http.StatusOK, `{"status":"identical","total_commits":0,"commits":[]}`)
		if _, err := w.RunCommitsOf(t.Context(), "acme/widgets", fakeRepoID, pair[0], pair[1]); err == nil ||
			len(*asked) != 0 {
			t.Errorf("a comparison of %q with %q answered %v and asked %q, want refused unasked", pair[1], pair[0],
				err, *asked)
		}
	}
}
