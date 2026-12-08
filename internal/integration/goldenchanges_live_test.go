package integration

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
)

// WHAT A GOLDEN'S REBUILD READS OF A DEFAULT BRANCH, AGAINST GITHUB ITSELF (#1588). Opt-in, on
// the same workspaces App TestLiveGoldenBuildToken uses: it reads the default branch's head and
// asks again on GitHub's tag for it, records whether that 304 spent the installation's rate
// limit, compares the head's parent with it, compares a commit of another branch with it (a
// history the head is not ahead of, which a rebuild reads as truncated), and refuses a
// repository whose name names another id. It records what GitHub answers and asserts what
// billet decides from it. It writes nothing.
//
//	BILLET_LIVE_WORKSPACES_REPO=billet-testbed/ws-reference-app \
//	BILLET_LIVE_CHANGES_OTHER_BRANCH=setup-commands \
//	BILLET_LIVE_WORKSPACES_APP_ID=... BILLET_LIVE_WORKSPACES_INSTALLATION_ID=... \
//	BILLET_LIVE_WORKSPACES_KEY=/path/to/key.pem \
//	go test -run '^TestLiveGoldenChanges$' -v ./internal/integration
func TestLiveGoldenChanges(t *testing.T) {
	repo := os.Getenv("BILLET_LIVE_WORKSPACES_REPO")
	if repo == "" {
		t.Skip("BILLET_LIVE_WORKSPACES_REPO is unset; this test needs a real workspaces App and is opt-in")
	}

	appID, err := strconv.ParseInt(os.Getenv("BILLET_LIVE_WORKSPACES_APP_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_WORKSPACES_APP_ID: %v", err)
	}

	installationID, err := strconv.ParseInt(os.Getenv("BILLET_LIVE_WORKSPACES_INSTALLATION_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_WORKSPACES_INSTALLATION_ID: %v", err)
	}

	key, err := github.ReadPrivateKeyFile(os.Getenv("BILLET_LIVE_WORKSPACES_KEY"))
	if err != nil {
		t.Fatalf("read the workspaces App key: %v", err)
	}

	owner, _, ok := config.SplitRepository(repo)
	if !ok {
		t.Fatalf("BILLET_LIVE_WORKSPACES_REPO %q is not owner/name", repo)
	}

	ctx := t.Context()
	w := github.NewWorkspaceTokensAt("", github.OrganizationTarget(owner), appID, installationID, key)
	day := time.Now().UTC().Format(time.DateOnly)

	ref, err := w.ResolveRepository(ctx, repo)
	if err != nil {
		t.Fatalf("ResolveRepository: %v", err)
	}

	// THE HEAD, ASKED PLAINLY, then on GitHub's tag for it.
	first, err := w.ChangesSince(ctx, repo, ref.ID, "", "")
	if err != nil {
		t.Fatalf("ChangesSince with no commit: %v", err)
	}

	t.Logf("MEASURED %s: %s's default branch is at %s, tagged %s", day, repo, first.Head, first.ETag)

	if len(first.Head) != 40 || first.Compared || first.NotModified {
		t.Fatalf("a plain read answered %+v", first)
	}

	if first.ETag == "" {
		t.Fatal("GitHub tagged the head with nothing a rebuild could ask again on")
	}

	again, err := w.ChangesSince(ctx, repo, ref.ID, first.Head, first.ETag)
	if err != nil {
		t.Fatalf("ChangesSince on the tag: %v", err)
	}

	t.Logf("MEASURED %s: asked again on its tag, GitHub answered not modified %t", day, again.NotModified)

	if !again.NotModified {
		t.Errorf("asked on the tag of an unchanged head, GitHub answered %+v, want not modified", again)
	}

	// WHETHER A 304 SPENDS THE RATE LIMIT, with a token of the test's own, the same grant.
	measureConditionalCost(t, w, repo, first.Head, first.ETag)

	// THE HEAD'S PARENT COMPARED WITH IT: ahead, its files listed.
	if parent := parentOf(t, w, repo, first.Head); parent != "" {
		changes, err := w.ChangesSince(ctx, repo, ref.ID, parent, "")
		if err != nil {
			t.Fatalf("ChangesSince from the head's parent: %v", err)
		}

		t.Logf("MEASURED %s: from its parent %s, the head changed %d paths %v (truncated %t)", day, parent,
			len(changes.Files), changes.Files, changes.Truncated)

		if !changes.Compared || changes.Truncated || len(changes.Files) == 0 {
			t.Errorf("one commit ahead answered %+v, want a whole list", changes)
		}
	} else {
		t.Logf("NOT MEASURED: %s's head has no parent", repo)
	}

	// A COMMIT THE HEAD IS NOT AHEAD OF: a rebuild cannot list what that side held, and reads
	// it as truncated.
	if branch := os.Getenv("BILLET_LIVE_CHANGES_OTHER_BRANCH"); branch != "" {
		other := branchHead(t, w, repo, branch)

		changes, err := w.ChangesSince(ctx, repo, ref.ID, other, "")
		if err != nil {
			t.Fatalf("ChangesSince from branch %s: %v", branch, err)
		}

		t.Logf("MEASURED %s: from branch %s's %s, truncated %t (%s), %d paths listed", day, branch, other,
			changes.Truncated, changes.TruncatedWhy, len(changes.Files))

		if !changes.Truncated || !strings.Contains(changes.TruncatedWhy, "not ahead") {
			t.Errorf("a commit of another branch answered %+v, want truncated for a head not ahead of it", changes)
		}
	} else {
		t.Log("NOT MEASURED: BILLET_LIVE_CHANGES_OTHER_BRANCH is unset, so a diverged history is held only offline")
	}

	// ANOTHER ID IS NOT THIS REPOSITORY: nothing of it is read.
	if _, err := w.ChangesSince(ctx, repo, ref.ID+1, first.Head, ""); !errors.Is(err, github.ErrRepositoryMoved) {
		t.Errorf("ChangesSince for another id = %v, want ErrRepositoryMoved", err)
	}
}

// measureConditionalCost records the installation's remaining rate limit before and after a
// conditional read GitHub answers 304, with a build token the test mints and revokes.
func measureConditionalCost(t *testing.T, w github.WorkspaceTokens, repo, head, etag string) {
	t.Helper()

	tok, err := w.MintBuildToken(t.Context(), repo)
	if err != nil {
		t.Fatalf("MintBuildToken: %v", err)
	}

	defer func() {
		if err := w.Revoke(context.WithoutCancel(t.Context()), tok); err != nil {
			t.Errorf("revoke the build token: %v", err)
		}
	}()

	url := "https://api.github.com/repositories/" + strconv.FormatInt(tok.RepositoryID, 10) + "/commits/HEAD"

	plain, before, _ := rawRead(t, url, tok.Bearer(), "application/vnd.github.sha", "")
	cond, after, _ := rawRead(t, url, tok.Bearer(), "application/vnd.github.sha", etag)
	_, later, _ := rawRead(t, url, tok.Bearer(), "application/vnd.github.sha", "")

	t.Logf("MEASURED %s: rate limit remaining %s after a plain read (%d), %s after a 304 (%d), %s after a plain "+
		"read again (head %s)", time.Now().UTC().Format(time.DateOnly), before, plain, after, cond, later, head)

	if cond != http.StatusNotModified {
		t.Errorf("the conditional read answered %d, want 304, so what it spent is not a 304's", cond)
	}
}

// rawRead is one GET with bearer, answering its status, the rate limit remaining it reports,
// and its body.
func rawRead(t *testing.T, url, bearer, accept, etag string) (int, string, []byte) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatalf("build a request: %v", err)
	}

	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", accept)

	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}

	return resp.StatusCode, resp.Header.Get("X-Ratelimit-Remaining"), body
}

// parentOf is head's first parent, read with a build token the test mints and revokes; empty
// for a root commit.
func parentOf(t *testing.T, w github.WorkspaceTokens, repo, head string) string {
	t.Helper()

	var commit struct {
		Parents []struct {
			SHA string `json:"sha"`
		} `json:"parents"`
	}

	readJSON(t, w, repo, "/commits/"+head, &commit)

	if len(commit.Parents) == 0 {
		return ""
	}

	return commit.Parents[0].SHA
}

// branchHead is the commit branch names.
func branchHead(t *testing.T, w github.WorkspaceTokens, repo, branch string) string {
	t.Helper()

	var ref struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}

	readJSON(t, w, repo, "/branches/"+branch, &ref)

	if len(ref.Commit.SHA) != 40 {
		t.Fatalf("branch %s answered no whole commit", branch)
	}

	return ref.Commit.SHA
}

// readJSON reads path of repo by its id into v, with a build token it mints and revokes.
func readJSON(t *testing.T, w github.WorkspaceTokens, repo, path string, v any) {
	t.Helper()

	tok, err := w.MintBuildToken(t.Context(), repo)
	if err != nil {
		t.Fatalf("MintBuildToken: %v", err)
	}

	defer func() {
		if err := w.Revoke(context.WithoutCancel(t.Context()), tok); err != nil {
			t.Errorf("revoke the build token: %v", err)
		}
	}()

	url := "https://api.github.com/repositories/" + strconv.FormatInt(tok.RepositoryID, 10) + path

	status, _, body := rawRead(t, url, tok.Bearer(), "application/vnd.github+json", "")
	if status != http.StatusOK {
		t.Fatalf("GET %s answered %d", path, status)
	}

	if err := json.Unmarshal(body, v); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
}
