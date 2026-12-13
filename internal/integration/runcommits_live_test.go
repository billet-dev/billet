package integration

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
)

// WHAT A SCHEDULED RUN'S PUBLISH READS OF ITS START AND ITS BRANCH, AGAINST GITHUB ITSELF (#1425).
// Opt-in, on the workspaces App TestLiveGoldenChanges uses, and a branch the caller made of one
// commit on the default branch under an identity of its own: it reads which commit the default
// branch, its name in short and in full and its own object name each name, and compares the branch's
// commit with the default branch's head (ahead, the commit listed with the emails git recorded), the head
// with itself (identical), the head with the branch's commit (behind) and a commit that is not there. It
// records what GitHub answers, never an email, and asserts what billet decides from it. It writes
// nothing.
//
//	BILLET_LIVE_WORKSPACES_REPO=billet-testbed/ws-proof-a \
//	BILLET_LIVE_RUN_BRANCH=<a branch of one commit on main> \
//	BILLET_LIVE_RUN_EMAIL=<the email its commit's author and committer recorded> \
//	BILLET_LIVE_WORKSPACES_APP_ID=... BILLET_LIVE_WORKSPACES_INSTALLATION_ID=... \
//	BILLET_LIVE_WORKSPACES_KEY=/path/to/key.pem \
//	go test -run '^TestLiveRunCommits$' -v ./internal/integration
func TestLiveRunCommits(t *testing.T) {
	repo, branch, email := os.Getenv("BILLET_LIVE_WORKSPACES_REPO"), os.Getenv("BILLET_LIVE_RUN_BRANCH"),
		os.Getenv("BILLET_LIVE_RUN_EMAIL")
	if repo == "" || branch == "" || email == "" {
		t.Skip("BILLET_LIVE_WORKSPACES_REPO, BILLET_LIVE_RUN_BRANCH or BILLET_LIVE_RUN_EMAIL is unset; this test " +
			"needs a real workspaces App and a branch made for it, and is opt-in")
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

	// THE START, BY EVERY SPELLING A SCHEDULE'S REF MAY TAKE.
	head, err := w.CommitOf(ctx, repo, ref.ID, "")
	if err != nil {
		t.Fatalf("CommitOf the default branch: %v", err)
	}

	for _, spelling := range []string{"main", "refs/heads/main", head} {
		got, err := w.CommitOf(ctx, repo, ref.ID, spelling)
		t.Logf("MEASURED %s: the commit %q names is %s (%v), the default branch's head %s", day, spelling, got, err,
			head)

		if err != nil || got != head {
			t.Errorf("CommitOf(%q) = %s (%v), want the default branch's head %s", spelling, got, err, head)
		}
	}

	if got, err := w.CommitOf(ctx, repo, ref.ID, "refs/heads/no-such-branch-billet"); err == nil {
		t.Errorf("CommitOf a branch that is not there answered %s, want an error", got)
	} else {
		t.Logf("MEASURED %s: a ref that is not there: %v", day, err)
	}

	// THE BRANCH AGAINST THE START, BY ITS COMMIT: ahead, by its one commit, under the identity it was
	// made with.
	tip, err := w.CommitOf(ctx, repo, ref.ID, branch)
	if err != nil {
		t.Fatalf("CommitOf the branch: %v", err)
	}

	ahead, err := w.RunCommitsOf(ctx, repo, ref.ID, head, tip)
	if err != nil {
		t.Fatalf("RunCommitsOf the branch: %v", err)
	}

	authored := len(ahead.Commits) == 1 && ahead.Commits[0].AuthorEmail == email
	committed := len(ahead.Commits) == 1 && ahead.Commits[0].CommitterEmail == email
	t.Logf("MEASURED %s: the branch against the head is %q, %d commits listed (whole %t), its author's email "+
		"the one given %t, its committer's %t", day, ahead.Status, len(ahead.Commits), ahead.Listed, authored,
		committed)

	if len(ahead.Commits) == 1 {
		t.Logf("MEASURED %s: GitHub maps the commit's author to account %d and its committer to %d", day,
			ahead.Commits[0].AuthorID, ahead.Commits[0].CommitterID)
	}

	if ahead.Status != "ahead" || !ahead.Listed || !authored || !committed {
		t.Errorf("the branch against the head answered %q listed %t, author %t, committer %t; want ahead, its one "+
			"commit listed under the email given", ahead.Status, ahead.Listed, authored, committed)
	}

	same, err := w.RunCommitsOf(ctx, repo, ref.ID, head, head)
	t.Logf("MEASURED %s: the head against itself is %q with %d commits (%v)", day, same.Status, len(same.Commits), err)

	if err != nil || same.Status != "identical" || len(same.Commits) != 0 || !same.Listed {
		t.Errorf("the head against itself answered %+v (%v), want identical with nothing listed", same, err)
	}

	behind, err := w.RunCommitsOf(ctx, repo, ref.ID, tip, head)
	t.Logf("MEASURED %s: the head against the branch's commit is %q with %d commits (%v)", day, behind.Status,
		len(behind.Commits), err)

	if err != nil || behind.Status != "behind" {
		t.Errorf("the head against the branch's commit answered %+v (%v), want behind", behind, err)
	}

	if got, err := w.RunCommitsOf(ctx, repo, ref.ID, head, strings.Repeat("0", 40)); err == nil {
		t.Errorf("a comparison with a commit that is not there answered %+v, want an error", got)
	} else {
		t.Logf("MEASURED %s: a comparison with a commit that is not there: %v", day, err)
	}
}
