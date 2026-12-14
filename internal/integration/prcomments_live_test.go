package integration_test

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/prcomment"
)

// WHAT A PULL REQUEST'S COMMENT RESTS ON, MEASURED (#519, ADR-061).
//
// billet writes its comment through a comments App holding `pull_requests: write`, with a token minted for
// the one repository and that one permission, and finds it again among the pull request's comments by the
// App's id and its marker. That GitHub lets such a token create, edit and list a pull request's comments,
// and names the App on each, is GitHub's to say, so it is measured against GitHub: a fake answers what
// billet's author expects, which is the thing being measured. It also says how GitHub answers a body at and
// just past 65,536 characters, or at the sizes BILLET_LIVE_COMMENTS_SIZES lists.
//
// It needs an App holding `pull_requests: write` (and `metadata: read`), installed on a repository with an
// open pull request:
//
//	BILLET_LIVE_COMMENTS_APP_ID=123 \
//	BILLET_LIVE_COMMENTS_INSTALLATION_ID=456 \
//	BILLET_LIVE_COMMENTS_KEY=/path/to/app-private-key.pem \
//	BILLET_LIVE_COMMENTS_ORG=owner \
//	BILLET_LIVE_COMMENTS_REPO_ID=789 \
//	BILLET_LIVE_COMMENTS_PR=12 \
//	go test ./internal/integration/ -run TestLivePullRequestComments -v -count=1
//
// It leaves the comments it made on the pull request, named in its log, for whoever runs it to delete; it
// revokes every token it minted.
func TestLivePullRequestComments(t *testing.T) {
	org := os.Getenv("BILLET_LIVE_COMMENTS_ORG")
	if org == "" {
		t.Skip("BILLET_LIVE_COMMENTS_ORG is unset; this test needs a real App holding pull_requests: write and is opt-in")
	}

	number := func(name string) int64 {
		t.Helper()
		n, err := strconv.ParseInt(os.Getenv(name), 10, 64)
		if err != nil || n <= 0 {
			t.Fatalf("%s must be a positive number: %v", name, err)
		}

		return n
	}
	appID, installation := number("BILLET_LIVE_COMMENTS_APP_ID"), number("BILLET_LIVE_COMMENTS_INSTALLATION_ID")
	repoID, pr := number("BILLET_LIVE_COMMENTS_REPO_ID"), number("BILLET_LIVE_COMMENTS_PR")
	key, err := github.ReadPrivateKeyFile(os.Getenv("BILLET_LIVE_COMMENTS_KEY"))
	if err != nil {
		t.Fatalf("read the App's key: %v", err)
	}

	app := github.NewCommentsAppAt("", github.OrganizationTarget(org), appID, installation, key)
	session, err := app.Open(t.Context(), repoID)
	if err != nil {
		t.Fatalf("a session's token, pull_requests write alone, for repository %d: %v", repoID, err)
	}
	defer session.Close(t.Context())
	t.Log("minted a token for the one repository with exactly pull_requests: write")

	// THE CREATE, ITS NAMES THE HARDEST A WORKFLOW COULD GIVE.
	names := []string{"@octocat please look", "fixes #1", "0123456789abcdef0123456789abcdef01234567",
		"https://example.com/x", "TICKET-123", "a | b"}
	jobs := make([]prcomment.Job, 0, len(names))
	for i, n := range names {
		jobs = append(jobs, prcomment.Job{Workflow: n, Name: n, Tier: "live", State: prcomment.Waiting,
			Lease: strings.Repeat(strconv.Itoa(i), 32)})
	}
	// A MARKER OF THIS RUN'S OWN, so a comment an earlier run left is never this run's, and Find holds to it.
	marker := "<!-- billet live probe " + strconv.FormatInt(time.Now().UnixNano(), 10) + " -->"
	body := marker + "\n" + prcomment.Render(prcomment.Comment{Jobs: jobs})
	id, err := session.Create(t.Context(), pr, body)
	if err != nil {
		t.Fatalf("create a comment with pull_requests: write alone: %v", err)
	}
	t.Logf("created comment %d (its answer named this App)", id)

	// THE EDIT, ITS ANSWER NAMING THE SAME COMMENT.
	edited := body + "\nedited\n"
	if err := session.Edit(t.Context(), id, edited); err != nil {
		t.Fatalf("edit comment %d: %v", id, err)
	}
	t.Logf("edited comment %d", id)

	// THE LIST, THE COMMENT FOUND BY THIS APP'S ID AND THE MARKER.
	found, ok, err := session.Find(t.Context(), pr, marker)
	if err != nil || !ok || found.ID != id || found.Body != edited {
		t.Fatalf("find billet's comment: %+v, %v, %v; want %d as edited", found, ok, err, id)
	}
	t.Logf("found comment %d among the pull request's comments by the App's id and the marker", id)

	// THE SIZE: one body at 65,536 characters and one past it, each said as GitHub answered it.
	sizes := []int{65536, 65537}
	if raw := os.Getenv("BILLET_LIVE_COMMENTS_SIZES"); raw != "" {
		sizes = nil
		for _, f := range strings.Split(raw, ",") {
			n, err := strconv.Atoi(f)
			if err != nil || n < 100 {
				t.Fatalf("BILLET_LIVE_COMMENTS_SIZES: %q is no size", f)
			}
			sizes = append(sizes, n)
		}
	}
	for _, size := range sizes {
		filler := marker + " size " + strconv.Itoa(size) + "\n"
		big := filler + strings.Repeat("x", size-len(filler))
		got, err := session.Create(t.Context(), pr, big)
		switch {
		case err == nil:
			t.Logf("a body of %d characters was accepted as comment %d", len(big), got)
		case errors.Is(err, github.ErrCommentRefused):
			t.Logf("a body of %d characters was refused as a body (GitHub's 422 for a body too long): %v", len(big), err)
		default:
			t.Logf("a body of %d characters was answered otherwise: %v", len(big), err)
		}
	}
}
