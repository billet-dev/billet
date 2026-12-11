package integration_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/github"
)

// WHAT GITHUB ANSWERS BILLET'S OWN OPEN OF A SCHEDULED RUN'S PULL REQUEST, MEASURED (#1321,
// ADR-056).
//
// billet opens a finished run's pull request through the workspaces App with a token it mints
// for that one repository that may only write pull requests and read its contents, and reads
// GitHub's 422s by their words: one already open for the head, and a head with nothing its base
// lacks. Each is GitHub's to answer, so each is asked of GitHub through the production path,
// WorkspaceTokens.OpenPullRequest (the owner's proof by ids, the repository's read, the base's,
// the mint, the open and the revoke), and BranchState read back as the controller reads it. It
// needs what TestLiveWorkspacesApp needs, and `gh` signed in as the organisation's owner, which
// makes the branches and closes and removes what the run made:
//
//	BILLET_LIVE_WORKSPACES_APP_ID=123 \
//	BILLET_LIVE_WORKSPACES_INSTALLATION_ID=456 \
//	BILLET_LIVE_WORKSPACES_KEY=/path/to/workspaces-app-private-key.pem \
//	BILLET_LIVE_WORKSPACES_REPO=owner/a \
//	BILLET_LIVE_WORKSPACES_WRITER=login-with-write \
//	BILLET_LIVE_REPORT_DIR=/tmp/billet-scheduled-pr \
//	go test ./internal/integration/ -run '^TestLiveScheduledRunPullRequest$' -v -count=1
//
// It makes two branches named billet-live-pr-<time>, one a commit ahead of the default branch
// and one at it, opens a pull request from the first, and closes it and deletes both branches
// before it ends, on a context of its own, whether or not it passed.
func TestLiveScheduledRunPullRequest(t *testing.T) {
	repo := os.Getenv("BILLET_LIVE_WORKSPACES_REPO")
	if repo == "" {
		t.Skip("BILLET_LIVE_WORKSPACES_REPO is unset; this test needs a real workspaces App and is opt-in")
	}

	required := func(name string) string {
		v := os.Getenv(name)
		if v == "" {
			t.Fatalf("%s is required once BILLET_LIVE_WORKSPACES_REPO is set", name)
		}

		return v
	}

	writer := required("BILLET_LIVE_WORKSPACES_WRITER")

	appID, err := strconv.ParseInt(required("BILLET_LIVE_WORKSPACES_APP_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_WORKSPACES_APP_ID: %v", err)
	}

	installationID, err := strconv.ParseInt(required("BILLET_LIVE_WORKSPACES_INSTALLATION_ID"), 10, 64)
	if err != nil {
		t.Fatalf("BILLET_LIVE_WORKSPACES_INSTALLATION_ID: %v", err)
	}

	key, err := github.ReadPrivateKeyFile(required("BILLET_LIVE_WORKSPACES_KEY"))
	if err != nil {
		t.Fatalf("BILLET_LIVE_WORKSPACES_KEY: %v", err)
	}

	owner, _, ok := strings.Cut(repo, "/")
	if !ok {
		t.Fatalf("BILLET_LIVE_WORKSPACES_REPO %q is not owner/name", repo)
	}

	report := scheduledPRReport{StartedAt: time.Now().UTC(), Repository: repo}
	defer report.write(t)

	ctx := t.Context()
	w := github.NewWorkspaceTokensAt("", github.OrganizationTarget(owner), appID, installationID, key)

	ref, err := w.ResolveRepository(ctx, repo)
	if err != nil {
		t.Fatalf("the installation does not reach %s: %v", repo, err)
	}

	req, err := w.ResolveWorkspaceRequest(ctx, repo, writer)
	if err != nil {
		t.Fatalf("resolve %s on %s: %v", writer, repo, err)
	}

	report.RepositoryID = ref.ID

	base := defaultHead(t, repo)
	stamp := time.Now().UTC().Format("20060102t150405")
	ahead, level := "billet-live-pr-"+stamp, "billet-live-pr-"+stamp+"-level"

	// WHAT THIS RUN LEAVES BEHIND, cleared as the owner on a context that outlives the test's.
	var (
		made   []string
		opened []int
	)

	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
		defer cancel()

		for _, number := range opened {
			if out, err := ghAPI(c, "-X", "PATCH", "repos/"+repo+"/pulls/"+strconv.Itoa(number), "-f",
				"state=closed"); err != nil {
				t.Errorf("closing %s's pull request %d with gh: %v: %s", repo, number, err, out)
			}
		}

		for _, branch := range made {
			if out, err := ghAPI(c, "-X", "DELETE", "repos/"+repo+"/git/refs/heads/"+branch); err != nil {
				t.Errorf("deleting %s's branch %s with gh: %v: %s", repo, branch, err, out)
			}
		}
	})

	// TWO BRANCHES, AS THE OWNER: one a commit ahead of the default branch, one at it.
	for _, branch := range []string{ahead, level} {
		if out, err := ghAPI(ctx, "-X", "POST", "repos/"+repo+"/git/refs", "-f", "ref=refs/heads/"+branch, "-f",
			"sha="+base); err != nil {
			t.Fatalf("create %s with gh: %v: %s", branch, err, out)
		}

		made = append(made, branch)
	}

	out, err := ghAPI(ctx, "-X", "PUT", "repos/"+repo+"/contents/billet-live-pr/"+stamp+".txt", "-f",
		"message=billet live pull request "+stamp, "-f", "branch="+ahead, "-f",
		"content="+base64.StdEncoding.EncodeToString([]byte("billet "+stamp+"\n")), "--jq", ".commit.sha")
	if err != nil {
		t.Fatalf("commit to %s with gh: %v: %s", ahead, err, out)
	}

	commit := strings.TrimSpace(string(out))

	// A BRANCH THAT IS NOT THERE, read with a freshly minted token: GitHub's 404, read as not
	// pushed, never an error.
	state0, err := w.BranchState(ctx, repo, ref.ID, ahead+"-no-such-branch")
	report.NoSuchBranch = outcome(err)

	if err != nil || state0.Pushed || state0.DefaultBranch == "" {
		t.Errorf("BranchState of a branch that is not there = %+v (%v), want not pushed, its default named", state0,
			err)
	}
	ask := github.PullRequestAsk{Repository: repo, RepositoryID: ref.ID, Head: ahead, Base: ahead + "-no-such-base",
		Title: "billet live: " + ahead, Body: "billet's live test of a scheduled run's open (#1321); closed at its end."}

	// THE OPEN, through the production path, into a base that is no branch: the minted token,
	// which may only write pull requests and read the contents, reads the base 404, and the open
	// is made into the default branch.
	got, err := w.OpenPullRequest(ctx, req, ask)
	report.Open = outcome(err)

	if err != nil {
		t.Fatalf("billet's open of %s was refused: %v", ahead, err)
	}

	opened = append(opened, got.Number)
	report.Number, report.URL, report.Base = got.Number, got.URL, got.Base

	if want := regexp.MustCompile(`^https://github\.com/` + regexp.QuoteMeta(repo) + `/pull/[1-9][0-9]*$`); !want.MatchString(got.URL) ||
		got.Base != state0.DefaultBranch {
		t.Errorf("the open answered %+v", got)
	}

	// THE BRANCH READ AS THE CONTROLLER READS IT: pushed, at the commit, its pull request open.
	state, err := w.BranchState(ctx, repo, ref.ID, ahead)
	report.BranchState = outcome(err)

	if err != nil || !state.Pushed || state.Head != commit || state.PRNumber != got.Number || !state.PROpen ||
		state.DefaultBranch == "" {
		t.Errorf("BranchState of %s = %+v (%v), want pushed at %s with pull request %d open", ahead, state, err, commit,
			got.Number)
	}

	// AGAIN: GitHub's 422 for one already open, read as such.
	_, err = w.OpenPullRequest(ctx, req, ask)
	report.OpenAgain = outcome(err)

	if !errors.Is(err, github.ErrPullRequestExists) {
		t.Errorf("a second open of %s answered %v, want ErrPullRequestExists", ahead, err)
	}

	// A HEAD WITH NOTHING ITS BASE LACKS: GitHub's 422 for no commits, read as such.
	level2 := ask
	level2.Head, level2.Title = level, "billet live: "+level

	_, err = w.OpenPullRequest(ctx, req, level2)
	report.NoCommits = outcome(err)

	if !errors.Is(err, github.ErrNoCommitsBetween) {
		t.Errorf("an open of %s, at its base, answered %v, want ErrNoCommitsBetween", level, err)
	}

	// INTO ANOTHER BRANCH, NOT THE DEFAULT: the base is read with the minted token, and taken.
	into := ask
	into.Base, into.Title = level, "billet live: "+ahead+" into "+level

	intoGot, err := w.OpenPullRequest(ctx, req, into)
	report.IntoOtherBase = outcome(err)

	if err != nil || intoGot.Base != level {
		t.Errorf("an open of %s into %s answered %+v (%v), want opened into %s", ahead, level, intoGot, err, level)
	}

	if intoGot.Number > 0 {
		opened = append(opened, intoGot.Number)
	}

	// THE BASE ITSELF: refused before anything is minted.
	same := ask
	same.Head = state.DefaultBranch

	_, err = w.OpenPullRequest(ctx, req, same)
	report.HeadIsBase = outcome(err)

	if !errors.Is(err, github.ErrHeadIsBase) {
		t.Errorf("an open of the default branch answered %v, want ErrHeadIsBase", err)
	}
}

// scheduledPRReport is what the run measured, with no credential in it.
type scheduledPRReport struct {
	StartedAt     time.Time `json:"started_at"`
	Repository    string    `json:"repository"`
	RepositoryID  int64     `json:"repository_id"`
	Open          string    `json:"open"`
	Number        int       `json:"number"`
	URL           string    `json:"url"`
	Base          string    `json:"base"`
	BranchState   string    `json:"branch_state"`
	OpenAgain     string    `json:"open_again"`
	NoCommits     string    `json:"no_commits"`
	NoSuchBranch  string    `json:"no_such_branch"`
	IntoOtherBase string    `json:"into_other_base"`
	HeadIsBase    string    `json:"head_is_base"`
}

func (r *scheduledPRReport) write(t *testing.T) {
	t.Helper()

	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		t.Errorf("render the report: %v", err)

		return
	}

	t.Logf("REPORT:\n%s", b)

	if dir := os.Getenv("BILLET_LIVE_REPORT_DIR"); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Errorf("create the report directory: %v", err)

			return
		}

		path := dir + "/scheduled-pr-" + r.StartedAt.Format("20060102T150405Z") + ".json"
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Errorf("write the report: %v", err)
		}
	}
}

// outcome names what an open or a read came to, in billet's own words, which quote no token.
func outcome(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, github.ErrPullRequestExists):
		return "exists: " + err.Error()
	case errors.Is(err, github.ErrNoCommitsBetween):
		return "no commits: " + err.Error()
	case errors.Is(err, github.ErrHeadIsBase):
		return "head is base: " + err.Error()
	default:
		return "error: " + err.Error()
	}
}
